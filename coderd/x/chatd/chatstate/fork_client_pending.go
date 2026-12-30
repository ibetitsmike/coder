package chatstate

// This file is fork code: it parks a chat in requires_action on the pending
// row and the pending marker of a client control action (#724). chatd's
// forkParkClientPending and enterClientPending call it in the transaction
// that inserts both. Only a turn with the CLI runtime parks a call, and
// nothing in production sets that runtime yet. The row is the payload and dbcrypt may
// delete it. The marker holds no secret, so it outlives the payload and
// keeps the call from passing as a historical one. ForkCompleteClientPending
// answers that call with the client's result, forkPendingToolCancellations
// closes it on timeout and interrupt, and forkDropClientPending drops both
// when another transition closes every call.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
)

// ForkEnterClientPending is [Tx.EnterRequiresAction] for a client control
// action. The history holds that action as a bash call, which
// pendingDynamicToolCallIDs does not count, so EnterRequiresAction refuses
// it. This entry counts no dynamic tool instead: the last live assistant
// message of the chat must hold one unanswered bash call and nothing else
// the provider did not run, and its row in chat_client_pending_calls and
// its marker in chat_client_pending_markers must both name that call and
// the digest of its persisted input. Only both open it, so a chat with no
// row or no marker, a row on a local or dynamic call, a second call,
// answered or not, and a row or marker of another input are refused. It
// applies the transition matrix, the database deadline and the execution
// state of EnterRequiresAction.
func (tx *Tx) ForkEnterClientPending(input EnterRequiresActionInput) (EnterRequiresActionResult, error) {
	chat, from, err := tx.requireFromAllowed(TransitionEnterRequiresAction, input.Snapshot)
	if err != nil {
		return EnterRequiresActionResult{}, err
	}
	if err := tx.forkRequireTxChat(TransitionEnterRequiresAction, chat, from); err != nil {
		return EnterRequiresActionResult{}, err
	}
	pending, err := tx.forkClientPendingOutstanding(chat)
	if err != nil {
		return EnterRequiresActionResult{}, err
	}
	if !pending {
		return EnterRequiresActionResult{}, newTransitionError(
			TransitionEnterRequiresAction, from,
			"no pending client call",
		)
	}
	now, err := tx.store.GetDatabaseNow(tx.ctx)
	if err != nil {
		return EnterRequiresActionResult{}, xerrors.Errorf("get db now: %w", err)
	}
	deadline := sql.NullTime{Time: now.Add(requiresActionTimeout), Valid: true}
	if _, err := tx.applyExecutionState(executionStateUpdate{
		Status:                   database.ChatStatusRequiresAction,
		Archived:                 false,
		WorkerID:                 chat.WorkerID,
		RunnerID:                 chat.RunnerID,
		LastError:                chat.LastError,
		RequiresActionDeadlineAt: deadline,
	}); err != nil {
		return EnterRequiresActionResult{}, xerrors.Errorf("set requires_action: %w", err)
	}
	return EnterRequiresActionResult{
		RequiresActionDeadlineAt: deadline,
	}, nil
}

// ForkCompleteClientPendingInput configures [Tx.ForkCompleteClientPending].
// ChatID, AssistantMessageID, ProviderCallID, OriginalInputDigest, ToolName
// and Args are the pending call the caller read and showed its client: the
// binding of the row, with the name of the dynamic tool and the effective
// input.
type ForkCompleteClientPendingInput struct {
	Snapshot *ChatSnapshot

	CreatedBy     uuid.UUID
	ModelConfigID uuid.UUID

	ChatID              uuid.UUID
	AssistantMessageID  int64
	ProviderCallID      string
	OriginalInputDigest []byte
	ToolName            string
	Args                string

	Results []ToolResultInput
}

// ForkCompleteClientPending is [Tx.CompleteRequiresAction] for the client
// control action that ForkEnterClientPending parked. The locked chat must
// be the chat of the input, its last live assistant message must hold the
// sole unanswered bash call that ForkEnterClientPending checks, and that
// message must have a row and a marker that name the call and the digest
// of its persisted input. The row must also be the binding of the input:
// the same message, provider call ID, digest, tool and args. Results must
// hold exactly one valid result for that call. Anything else fails before
// any write, and nothing falls back to the dynamic completion. It deletes
// the row and the marker, each of which must delete exactly one row,
// inserts one tool result under the bash name and the provider call ID,
// with the output and error flag of the result, and returns the chat to
// running as CompleteRequiresAction does, all in the transaction of the
// caller. A call that ForkClaimClientPending claimed is refused: only
// ForkFinishClientPending answers it. It leaves the queue as it is and runs
// no hook. No error holds the args.
func (tx *Tx) ForkCompleteClientPending(input ForkCompleteClientPendingInput) (CompleteRequiresActionResult, error) {
	chat, from, pending, err := tx.forkRequireClientPendingBinding(input.Snapshot, forkClientPendingBinding{
		chatID:              input.ChatID,
		assistantMessageID:  input.AssistantMessageID,
		providerCallID:      input.ProviderCallID,
		originalInputDigest: input.OriginalInputDigest,
		toolName:            input.ToolName,
		args:                input.Args,
	})
	if err != nil {
		return CompleteRequiresActionResult{}, err
	}
	if pending.marker.PostClaimID.Valid {
		return CompleteRequiresActionResult{}, newTransitionErrorWithCause(TransitionCompleteRequiresAction, from,
			ErrInvalidState, "the pending client call is claimed")
	}
	return tx.forkAnswerClientPending(chat, from, pending, input.CreatedBy, input.ModelConfigID, input.Results, nil)
}

// forkClientPendingBinding is the pending call a caller read and showed its
// client: the chat, the assistant message, the provider call ID, the digest
// of the persisted input, the name of the dynamic tool and the effective
// input.
type forkClientPendingBinding struct {
	chatID              uuid.UUID
	assistantMessageID  int64
	providerCallID      string
	originalInputDigest []byte
	toolName            string
	args                string
}

// forkRequireClientPendingBinding applies the matrix of
// [Tx.CompleteRequiresAction] and returns the pending call of the locked
// chat when it is the call of binding. The snapshot must be the locked
// chat and the chat of binding. The last live assistant message must hold
// the sole unanswered bash call that ForkEnterClientPending checks, with a
// marker and a row that name the call and the digest of its persisted
// input, and the row must equal binding field by field. Anything else fails
// with [ErrInvalidState] before any write. It reads the claim of the marker
// and leaves it to the caller. No error holds the args.
func (tx *Tx) forkRequireClientPendingBinding(snapshot *ChatSnapshot, binding forkClientPendingBinding) (database.Chat, ExecutionState, forkClientPendingCall, error) {
	chat, from, err := tx.requireFromAllowed(TransitionCompleteRequiresAction, snapshot)
	if err != nil {
		return chat, from, forkClientPendingCall{}, err
	}
	invalid := func(message string) error {
		return newTransitionErrorWithCause(TransitionCompleteRequiresAction, from, ErrInvalidState, message)
	}
	if err := tx.forkRequireTxChat(TransitionCompleteRequiresAction, chat, from); err != nil {
		return chat, from, forkClientPendingCall{}, err
	}
	if chat.ID != binding.chatID {
		return chat, from, forkClientPendingCall{}, invalid("the pending client call is for another chat")
	}
	pending, ok, err := tx.forkClientPendingLookup(chat)
	if err != nil {
		return chat, from, forkClientPendingCall{}, err
	}
	var refusal string
	switch {
	case !ok || (!pending.hasRow && !pending.hasMarker):
		refusal = "no pending client call"
	case !pending.hasMarker:
		refusal = "the pending client call has no marker"
	case !pending.markerMatches():
		refusal = "the pending client marker does not match its call"
	case !pending.hasRow:
		refusal = "the pending client call has no row"
	case !pending.rowMatches():
		refusal = "the pending client row does not match its call"
	case pending.messageID != binding.assistantMessageID ||
		pending.row.ProviderCallID != binding.providerCallID ||
		subtle.ConstantTimeCompare(pending.row.OriginalInputDigest, binding.originalInputDigest) != 1 ||
		pending.row.ToolName != binding.toolName ||
		pending.row.Args != binding.args:
		refusal = "the pending client call is not the submitted call"
	}
	if refusal != "" {
		return chat, from, forkClientPendingCall{}, invalid(refusal)
	}
	return chat, from, pending, nil
}

// forkAnswerClientPending validates the results for the call of pending,
// deletes its row and marker, each of which must delete exactly one row,
// inserts one tool result under the bash name and the provider call ID
// followed by suffix, and returns the chat to running with no deadline.
func (tx *Tx) forkAnswerClientPending(chat database.Chat, from ExecutionState, pending forkClientPendingCall, createdBy, modelConfigID uuid.UUID, results []ToolResultInput, suffix []Message) (CompleteRequiresActionResult, error) {
	calls := map[string]string{pending.call.ToolCallID: forkClientPendingBashTool}
	if bad := ValidateToolResults(results, calls); bad != nil {
		return CompleteRequiresActionResult{}, newTransitionErrorWithCause(
			TransitionCompleteRequiresAction, from, bad,
			toolResultTransitionMessage(bad.Cause),
		)
	}
	result := results[0]
	if err := tx.forkDeleteClientPending(pending); err != nil {
		return CompleteRequiresActionResult{}, err
	}
	raw, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{{
		Type:       codersdk.ChatMessagePartTypeToolResult,
		ToolCallID: pending.call.ToolCallID,
		ToolName:   forkClientPendingBashTool,
		Result:     result.Output,
		IsError:    result.IsError,
	}})
	if err != nil {
		return CompleteRequiresActionResult{}, xerrors.Errorf("marshal tool result: %w", err)
	}
	messages := append([]Message{{
		Role:           database.ChatMessageRoleTool,
		Content:        raw,
		Visibility:     database.ChatMessageVisibilityBoth,
		CreatedBy:      uuid.NullUUID{UUID: createdBy, Valid: true},
		ModelConfigID:  uuid.NullUUID{UUID: modelConfigID, Valid: true},
		ContentVersion: chatprompt.CurrentContentVersion,
	}}, suffix...)
	inserted, err := tx.insertMessages(messages)
	if err != nil {
		return CompleteRequiresActionResult{}, xerrors.Errorf("insert tool result: %w", err)
	}
	if _, err := tx.applyExecutionState(executionStateUpdate{
		Status:                   database.ChatStatusRunning,
		Archived:                 false,
		WorkerID:                 chat.WorkerID,
		RunnerID:                 chat.RunnerID,
		LastError:                chat.LastError,
		RequiresActionDeadlineAt: sql.NullTime{},
	}); err != nil {
		return CompleteRequiresActionResult{}, xerrors.Errorf("set running: %w", err)
	}
	return CompleteRequiresActionResult{InsertedMessages: inserted}, nil
}

// forkRefuseClientPendingComplete keeps [Tx.CompleteRequiresAction] off a
// client pending call. The chat API does not reserve the name bash for
// client tools, so on a chat that declares one, pendingDynamicToolCallIDs
// counts a client pending bash call as dynamic, and the direct completion
// would answer it without the checks and leave the row and the marker.
// When the last live assistant message has a pending marker or a pending
// row, whatever its call, the completion fails with [ErrInvalidState]
// before any write, and only ForkCompleteClientPending answers the call.
// A chat whose last assistant message has neither completes as before.
func (tx *Tx) forkRefuseClientPendingComplete(chat database.Chat, from ExecutionState) error {
	if err := tx.forkRequireTxChat(TransitionCompleteRequiresAction, chat, from); err != nil {
		return err
	}
	last, err := tx.store.GetLastChatMessageByRole(tx.ctx, database.GetLastChatMessageByRoleParams{
		ChatID: chat.ID,
		Role:   database.ChatMessageRoleAssistant,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return xerrors.Errorf("get last assistant message: %w", err)
	}
	pending, err := ForkHasClientPending(tx.ctx, tx.store, chat.ID, last.ID)
	if err != nil {
		return err
	}
	if pending {
		return forkClientPendingRefusal(from)
	}
	return nil
}

// ForkRefuseClientPendingPostToolUse keeps the dynamic post_tool_use hooks of
// SubmitToolResults off a client pending call. SubmitToolResults dispatches
// those hooks from a read snapshot before it takes the chat lock, so the
// locked refusal in [Tx.CompleteRequiresAction] comes after the hooks ran.
// Call it in that snapshot with the ID of the assistant message whose calls
// the results answer. It fails with the same [ErrInvalidState] as the locked
// refusal when that message, or the last assistant message of the chat, has
// a pending marker or a pending row. The second ID covers history whose last
// assistant message is hidden from the step, so the refusal here is never
// weaker than the locked one for the same snapshot. A step ID of zero means
// the history has no assistant message. A chat with neither completes as
// before.
func ForkRefuseClientPendingPostToolUse(ctx context.Context, store database.Store, chat database.Chat, stepMessageID int64) error {
	ids := make([]int64, 0, 2)
	if stepMessageID != 0 {
		ids = append(ids, stepMessageID)
	}
	last, err := store.GetLastChatMessageByRole(ctx, database.GetLastChatMessageByRoleParams{
		ChatID: chat.ID,
		Role:   database.ChatMessageRoleAssistant,
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return xerrors.Errorf("get last assistant message: %w", err)
	case last.ID != stepMessageID:
		ids = append(ids, last.ID)
	}
	for _, id := range ids {
		pending, err := ForkHasClientPending(ctx, store, chat.ID, id)
		if err != nil {
			return err
		}
		if !pending {
			continue
		}
		queue, err := LoadQueueState(ctx, store, chat.ID)
		if err != nil {
			return xerrors.Errorf("load queue state: %w", err)
		}
		return forkClientPendingRefusal(ClassifyExecutionState(chat, queue, true))
	}
	return nil
}

// ForkHasClientPending reports whether the assistant message has a pending
// marker or a pending row. The marker is read first: it outlives a payload
// that dbcrypt deleted, so a call whose row is gone still counts. chatd
// uses it to decide whether SubmitToolResults and the stream treat a chat
// as parked on a client pending call, as the refusals here do.
func ForkHasClientPending(ctx context.Context, store database.Store, chatID uuid.UUID, assistantMessageID int64) (bool, error) {
	fdb, err := forkdb.From(store)
	if err != nil {
		return false, xerrors.Errorf("fork queries: %w", err)
	}
	_, err = fdb.GetChatClientPendingMarker(ctx, forkdb.GetChatClientPendingMarkerParams{
		ChatID:             chatID,
		AssistantMessageID: assistantMessageID,
	})
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, xerrors.Errorf("get the pending marker: %w", err)
	}
	_, err = fdb.GetChatClientPendingCall(ctx, forkdb.GetChatClientPendingCallParams{
		ChatID:             chatID,
		AssistantMessageID: assistantMessageID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, xerrors.Errorf("get the pending row: %w", err)
	}
	return true, nil
}

func forkClientPendingRefusal(from ExecutionState) error {
	return newTransitionErrorWithCause(TransitionCompleteRequiresAction, from, ErrInvalidState,
		"a pending client call completes only through its row")
}

// forkRequireTxChat fails with [ErrInvalidState] when the snapshot is not
// the chat that tx locked. loadState trusts the snapshot of the caller, but
// insertMessages and applyExecutionState write to tx.chatID, so a transition
// that reads rows and messages through the snapshot chat must check that it
// is the same chat before it writes.
func (tx *Tx) forkRequireTxChat(t Transition, chat database.Chat, from ExecutionState) error {
	if chat.ID != tx.chatID {
		return newTransitionErrorWithCause(t, from, ErrInvalidState, "the snapshot is for another chat")
	}
	return nil
}

// forkClientPendingBashTool is chatd's forkCLIBashToolName. chatstate does
// not import the chatd runtime, so the name is a literal here.
const forkClientPendingBashTool = "bash"

// forkDropClientPending deletes every pending client row and marker of
// chat, in the transaction of the caller. The transitions that close every
// outstanding call, and ReconcileInvalidState, call it, so neither outlives
// the requires_action state it parks. It writes no result: the upstream
// cancellations of the caller stay as they are. It also deletes those of a
// deleted message and those that name another call or input, because
// these are the paths that recover a chat, and it reads no args, so a row
// dbcrypt cannot decrypt does not block them. A snapshot of another chat
// than the locked one fails with [ErrInvalidState], which rolls back the
// upstream writes of the caller with it.
func (tx *Tx) forkDropClientPending(chat database.Chat) error {
	if chat.ID != tx.chatID {
		return xerrors.Errorf("drop the pending client rows: the snapshot is for another chat: %w", ErrInvalidState)
	}
	fdb, err := forkdb.From(tx.store)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
	}
	if _, err := fdb.DeleteChatClientPendingCalls(tx.ctx, tx.chatID); err != nil {
		return xerrors.Errorf("delete the pending client rows: %w", err)
	}
	if _, err := fdb.DeleteChatClientPendingMarkers(tx.ctx, tx.chatID); err != nil {
		return xerrors.Errorf("delete the pending client markers: %w", err)
	}
	return nil
}

// forkDeleteClientPending deletes the row and the marker of pending that
// the lookup read. Each delete must remove exactly one row.
func (tx *Tx) forkDeleteClientPending(pending forkClientPendingCall) error {
	fdb, err := forkdb.From(tx.store)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
	}
	if pending.hasRow {
		deleted, err := fdb.DeleteChatClientPendingCall(tx.ctx, forkdb.DeleteChatClientPendingCallParams{
			ChatID:             tx.chatID,
			AssistantMessageID: pending.messageID,
			ProviderCallID:     pending.call.ToolCallID,
		})
		if err != nil {
			return xerrors.Errorf("delete the pending row: %w", err)
		}
		if deleted != 1 {
			return xerrors.Errorf("delete the pending row: deleted %d rows, want 1", deleted)
		}
	}
	if pending.hasMarker {
		deleted, err := fdb.DeleteChatClientPendingMarker(tx.ctx, forkdb.DeleteChatClientPendingMarkerParams{
			ChatID:             tx.chatID,
			AssistantMessageID: pending.messageID,
			ProviderCallID:     pending.call.ToolCallID,
		})
		if err != nil {
			return xerrors.Errorf("delete the pending marker: %w", err)
		}
		if deleted != 1 {
			return xerrors.Errorf("delete the pending marker: deleted %d rows, want 1", deleted)
		}
	}
	return nil
}

// forkClientPendingOutstanding reports whether the last live assistant
// message of chat holds the call of a pending client row and marker. Both
// must name that call and the digest of its persisted input.
func (tx *Tx) forkClientPendingOutstanding(chat database.Chat) (bool, error) {
	pending, ok, err := tx.forkClientPendingLookup(chat)
	if err != nil || !ok || !pending.hasRow || !pending.hasMarker {
		return false, err
	}
	return pending.rowMatches() && pending.markerMatches(), nil
}

// forkClientPendingCall is the sole unanswered bash call of the last live
// assistant message of a chat, with its pending row and its pending marker
// where they exist.
type forkClientPendingCall struct {
	messageID int64
	call      codersdk.ChatMessagePart
	row       forkdb.ChatClientPendingCall
	hasRow    bool
	marker    forkdb.ChatClientPendingMarker
	hasMarker bool
}

// markerMatches reports whether the marker names the call and the digest
// of its persisted input.
func (p forkClientPendingCall) markerMatches() bool {
	digest := sha256.Sum256(p.call.Args)
	return p.marker.ProviderCallID == p.call.ToolCallID &&
		subtle.ConstantTimeCompare(p.marker.OriginalInputDigest, digest[:]) == 1
}

// rowMatches reports whether the row names the call and the digest of its
// persisted input.
func (p forkClientPendingCall) rowMatches() bool {
	digest := sha256.Sum256(p.call.Args)
	return p.row.ProviderCallID == p.call.ToolCallID &&
		subtle.ConstantTimeCompare(p.row.OriginalInputDigest, digest[:]) == 1
}

// forkClientPendingLookup reads the call a pending client row can belong
// to. As chatd's forkCLIClientPendingOriginal requires, the last live
// assistant message must hold exactly one tool call that the provider did
// not run, counted before answered calls are dropped, and it must be an
// unanswered bash call with an ID. It reports false when the history has
// no such call, and reads the marker and the row of that message when it
// does.
func (tx *Tx) forkClientPendingLookup(chat database.Chat) (forkClientPendingCall, bool, error) {
	last, err := tx.store.GetLastChatMessageByRole(tx.ctx, database.GetLastChatMessageByRoleParams{
		ChatID: chat.ID,
		Role:   database.ChatMessageRoleAssistant,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return forkClientPendingCall{}, false, nil
	}
	if err != nil {
		return forkClientPendingCall{}, false, xerrors.Errorf("get last assistant message: %w", err)
	}
	parts, answered, err := assistantTurn(tx.ctx, tx.store, last)
	if err != nil {
		return forkClientPendingCall{}, false, err
	}
	var calls []codersdk.ChatMessagePart
	for _, p := range parts {
		if p.Type == codersdk.ChatMessagePartTypeToolCall && !p.ProviderExecuted {
			calls = append(calls, p)
		}
	}
	if len(calls) != 1 {
		return forkClientPendingCall{}, false, nil
	}
	call := calls[0]
	if call.ToolName != forkClientPendingBashTool || call.ToolCallID == "" || answered[call.ToolCallID] {
		return forkClientPendingCall{}, false, nil
	}
	fdb, err := forkdb.From(tx.store)
	if err != nil {
		return forkClientPendingCall{}, false, xerrors.Errorf("fork queries: %w", err)
	}
	pending := forkClientPendingCall{messageID: last.ID, call: call}
	pending.marker, err = fdb.GetChatClientPendingMarker(tx.ctx, forkdb.GetChatClientPendingMarkerParams{
		ChatID:             chat.ID,
		AssistantMessageID: last.ID,
	})
	switch {
	case err == nil:
		pending.hasMarker = true
	case !errors.Is(err, sql.ErrNoRows):
		return forkClientPendingCall{}, false, xerrors.Errorf("get the pending marker: %w", err)
	}
	pending.row, err = fdb.GetChatClientPendingCall(tx.ctx, forkdb.GetChatClientPendingCallParams{
		ChatID:             chat.ID,
		AssistantMessageID: last.ID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return pending, true, nil
	}
	if err != nil {
		return forkClientPendingCall{}, false, xerrors.Errorf("get the pending row: %w", err)
	}
	pending.hasRow = true
	return pending, true, nil
}

// forkPendingToolCancellations is the dynamic only
// synthesizePendingToolCancellations of [Tx.CancelRequiresAction] and of
// [Tx.Interrupt] from requires_action. When the chat has a pending dynamic
// call it returns the upstream cancellations unchanged. A requires_action
// chat whose last assistant message holds one unanswered bash call, the
// shape ForkEnterClientPending parks, gets one error result for that call,
// and its pending row and marker are deleted in the same transaction. They
// are checked first, because a chat may also declare a client tool named
// bash, and a client pending call must not pass as a dynamic one. With
// neither, a dynamic bash call keeps the upstream cancellation. The row may
// be gone already, for example after dbcrypt deleted the encrypted rows,
// and a marker alone still cancels the call so the chat cannot stay in
// requires_action. A row or marker that names another call or input fails
// closed with [ErrInvalidState] and writes nothing, and so does a snapshot
// of another chat than the locked one.
func (tx *Tx) forkPendingToolCancellations(chat database.Chat, from ExecutionState, transition Transition, reason string) ([]Message, error) {
	if err := tx.forkRequireTxChat(transition, chat, from); err != nil {
		return nil, err
	}
	var pending forkClientPendingCall
	var ok bool
	if chat.Status == database.ChatStatusRequiresAction {
		var err error
		pending, ok, err = tx.forkClientPendingLookup(chat)
		if err != nil {
			return nil, err
		}
	}
	if pending.hasRow || pending.hasMarker {
		if pending.hasMarker && !pending.markerMatches() {
			return nil, newTransitionErrorWithCause(transition, from, ErrInvalidState,
				"the pending client marker does not match its call")
		}
		if pending.hasRow && !pending.rowMatches() {
			return nil, newTransitionErrorWithCause(transition, from, ErrInvalidState,
				"the pending client row does not match its call")
		}
		if err := tx.forkDeleteClientPending(pending); err != nil {
			return nil, err
		}
	} else {
		cancels, err := synthesizePendingToolCancellations(tx.ctx, tx.store, chat, reason, true)
		if err != nil || len(cancels) > 0 || !ok {
			return cancels, err
		}
	}
	result := codersdk.ChatMessageToolResult(pending.call.ToolCallID, pending.call.ToolName,
		json.RawMessage(fmt.Sprintf("%q", reason)), true, false)
	raw, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{result})
	if err != nil {
		return nil, xerrors.Errorf("marshal synthetic tool result: %w", err)
	}
	return []Message{{
		Role:           database.ChatMessageRoleTool,
		Content:        raw,
		Visibility:     database.ChatMessageVisibilityBoth,
		ContentVersion: chatprompt.CurrentContentVersion,
		ModelConfigID:  uuid.NullUUID{UUID: chat.LastModelConfigID, Valid: true},
	}}, nil
}
