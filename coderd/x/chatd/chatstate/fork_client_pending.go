package chatstate

// This file is fork code: it parks a chat in requires_action on the pending
// row of a client control action (#724). chatd's enterClientPending calls it
// in the transaction that inserts the row, and nothing at runtime calls that
// yet.

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
)

// ForkEnterClientPending is [Tx.EnterRequiresAction] for a client control
// action. The history holds that action as a bash call, which
// pendingDynamicToolCallIDs does not count, so EnterRequiresAction refuses
// it. This entry counts no dynamic tool instead: the last live assistant
// message of the chat must hold one unanswered bash call and nothing else
// the provider did not run, and its row in chat_client_pending_calls must
// name that call and the digest of its persisted input. Only that row opens
// it, so a chat with no row, a row on a local or dynamic call, a second
// call, answered or not, and a row of another input are refused. It
// applies the transition matrix, the database deadline and the execution
// state of EnterRequiresAction.
func (tx *Tx) ForkEnterClientPending(input EnterRequiresActionInput) (EnterRequiresActionResult, error) {
	chat, from, err := tx.requireFromAllowed(TransitionEnterRequiresAction, input.Snapshot)
	if err != nil {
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

// forkClientPendingBashTool is chatd's forkCLIBashToolName. chatstate does
// not import the chatd runtime, so the name is a literal here.
const forkClientPendingBashTool = "bash"

// forkClientPendingOutstanding reports whether the last live assistant
// message of chat holds the call of a pending client row. As chatd's
// forkCLIClientPendingOriginal requires, the message must hold exactly one
// tool call that the provider did not run, counted before answered calls
// are dropped, and it must be an unanswered bash call with an ID. The row
// must name that call and the digest of its persisted input.
func (tx *Tx) forkClientPendingOutstanding(chat database.Chat) (bool, error) {
	last, err := tx.store.GetLastChatMessageByRole(tx.ctx, database.GetLastChatMessageByRoleParams{
		ChatID: chat.ID,
		Role:   database.ChatMessageRoleAssistant,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, xerrors.Errorf("get last assistant message: %w", err)
	}
	parts, answered, err := assistantTurn(tx.ctx, tx.store, last)
	if err != nil {
		return false, err
	}
	var calls []codersdk.ChatMessagePart
	for _, p := range parts {
		if p.Type == codersdk.ChatMessagePartTypeToolCall && !p.ProviderExecuted {
			calls = append(calls, p)
		}
	}
	if len(calls) != 1 {
		return false, nil
	}
	call := calls[0]
	if call.ToolName != forkClientPendingBashTool || call.ToolCallID == "" || answered[call.ToolCallID] {
		return false, nil
	}
	fdb, err := forkdb.From(tx.store)
	if err != nil {
		return false, xerrors.Errorf("fork queries: %w", err)
	}
	row, err := fdb.GetChatClientPendingCall(tx.ctx, forkdb.GetChatClientPendingCallParams{
		ChatID:             chat.ID,
		AssistantMessageID: last.ID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, xerrors.Errorf("get the pending row: %w", err)
	}
	digest := sha256.Sum256(call.Args)
	return row.ProviderCallID == call.ToolCallID &&
		subtle.ConstantTimeCompare(row.OriginalInputDigest, digest[:]) == 1, nil
}
