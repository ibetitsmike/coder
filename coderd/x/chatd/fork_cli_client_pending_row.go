package chatd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// forkCLIClientPendingCall is a client control action rebuilt from its
// pending row. Client is the call the client runs, under the name of the
// dynamic tool with the effective input. Persisted is the bash call that
// the history holds and the provider sees, under the name bash. Both keep
// the provider call ID.
type forkCLIClientPendingCall struct {
	AssistantMessageID int64
	Client             pendingDynamicToolCall
	Persisted          fantasy.ToolCallContent
}

// forkCLIClientPendingDigest is the original_input_digest of a bash call:
// the sha256 of its input as the store returns it. chat_messages.content is
// jsonb, which respaces and reorders the input, so the digest of the input
// the model sent differs from it.
func forkCLIClientPendingDigest(input string) []byte {
	digest := sha256.Sum256([]byte(input))
	return digest[:]
}

// forkCLIClientPendingOriginal locates the persisted bash call that a
// pending row belongs to. messages is the history of chatID as the store
// returns it. Every message must belong to chatID. The last live assistant
// message must hold exactly one tool call that the provider did not run,
// counted before answered calls are dropped, and that call must be an
// unanswered bash call with an ID.
func forkCLIClientPendingOriginal(chatID uuid.UUID, messages []database.ChatMessage) (int64, fantasy.ToolCallContent, error) {
	for _, msg := range messages {
		if msg.ChatID != chatID {
			return 0, fantasy.ToolCallContent{}, xerrors.New("the history holds a message of another chat")
		}
	}
	stepCalls, answered, messageID, err := lastStepToolCalls(messages)
	if err != nil {
		return 0, fantasy.ToolCallContent{}, err
	}
	if len(stepCalls) != 1 {
		return 0, fantasy.ToolCallContent{}, xerrors.Errorf("the last step has %d tool calls, not only a bash call", len(stepCalls))
	}
	call := stepCalls[0]
	if call.ToolName != forkCLIBashToolName || call.ToolCallID == "" {
		return 0, fantasy.ToolCallContent{}, xerrors.New("the last step's tool call is not a bash call")
	}
	if answered[call.ToolCallID] {
		return 0, fantasy.ToolCallContent{}, xerrors.New("the bash call is already answered")
	}
	return messageID, call, nil
}

// pendingChat refuses a chat that is not the chat of this snapshot. The
// catalog, the policy and the plan belong to that chat, so the row of
// another chat must not bind or reload under them.
func (s *forkCLISnapshot) pendingChat(chatID uuid.UUID) error {
	if s.env.Chat.ID == uuid.Nil {
		return xerrors.New("the snapshot has no chat")
	}
	if chatID != s.env.Chat.ID {
		return xerrors.New("the chat is not the chat of the snapshot")
	}
	return nil
}

// clientPendingRow builds the pending row of one bash call that
// preflightShell admitted as a client control action. chatID must be the
// chat of the snapshot. call is the call as the model sent it, which the
// plan records, and assistantMessageID is the assistant message the caller
// persisted it in. The history comes from db after that message is
// persisted, so the row binds to the call as the store holds it: the last
// step must be that message, the persisted call must be the call of
// forkCLIClientPendingOriginal, with the same ID and name and an input that
// decodes to the same value, and the digest is taken of the persisted input.
// So a later step that repeats the command under the same call ID does not
// inherit the hook output of the plan. The plan is checked as clientPending
// checks it, and runs no hook again. Nothing is written: the caller inserts
// the row. The caller must read the history and insert the row in one
// transaction that fences the history of the chat, for example under
// GetChatByIDForUpdate, so no step, edit or deletion lands between the read
// and the insert.
func (s *forkCLISnapshot) clientPendingRow(ctx context.Context, db database.Store, chatID uuid.UUID, assistantMessageID int64, call fantasy.ToolCallContent, plan forkCLIShellPlan, now time.Time) (forkdb.InsertChatClientPendingCallParams, error) {
	if err := s.pendingChat(chatID); err != nil {
		return forkdb.InsertChatClientPendingCallParams{}, err
	}
	messages, err := db.GetChatMessagesForPromptByChatID(ctx, chatID)
	if err != nil {
		return forkdb.InsertChatClientPendingCallParams{}, xerrors.Errorf("get chat history: %w", err)
	}
	return s.clientPendingRowFrom(chatID, messages, assistantMessageID, call, plan, now)
}

// clientPendingRowFrom is clientPendingRow on a history the caller read.
// Every error it returns is a binding the history or the plan refuses, not
// a failure of the store.
func (s *forkCLISnapshot) clientPendingRowFrom(chatID uuid.UUID, messages []database.ChatMessage, assistantMessageID int64, call fantasy.ToolCallContent, plan forkCLIShellPlan, now time.Time) (forkdb.InsertChatClientPendingCallParams, error) {
	if err := s.pendingChat(chatID); err != nil {
		return forkdb.InsertChatClientPendingCallParams{}, err
	}
	messageID, persisted, err := forkCLIClientPendingOriginal(chatID, messages)
	if err != nil {
		return forkdb.InsertChatClientPendingCallParams{}, err
	}
	if messageID != assistantMessageID {
		return forkdb.InsertChatClientPendingCallParams{}, xerrors.New("the last step is not the assistant message of the call")
	}
	if persisted.ToolCallID != call.ToolCallID || persisted.ToolName != call.ToolName || !forkCLISameJSON(persisted.Input, call.Input) {
		return forkdb.InsertChatClientPendingCallParams{}, xerrors.New("the persisted call is not the call")
	}
	pending, err := s.clientPendingPlan(call, plan)
	if err != nil {
		return forkdb.InsertChatClientPendingCallParams{}, err
	}
	if err := forkdb.ValidateChatClientPendingCallArgs(pending.Args); err != nil {
		return forkdb.InsertChatClientPendingCallParams{}, err
	}
	return forkdb.InsertChatClientPendingCallParams{
		ChatID:              chatID,
		AssistantMessageID:  messageID,
		ProviderCallID:      persisted.ToolCallID,
		ToolName:            pending.ToolName,
		Args:                pending.Args,
		OriginalInputDigest: forkCLIClientPendingDigest(persisted.Input),
		Now:                 now,
	}, nil
}

// reloadClientPending rebuilds the pending client control action of a chat
// from its marker and its row. chatID must be the chat of the snapshot, and
// messages is its history as the store returns it. The call must be the
// persisted call of forkCLIClientPendingOriginal, the marker and the row
// must both name its provider call ID and the digest of its input, the
// args must be a valid JSON object and the tool must still be a client
// control action of this snapshot under the same name. A missing marker or
// row, a marker that a submission claimed, a row that fails to decrypt and
// every mismatch are errors, so the caller replays nothing and fabricates
// no result. It runs no hook and decides no command again: the row records
// what the preflight decided. No error holds the args. This form, which
// checks the tool against the turn, has no caller yet.
func (s *forkCLISnapshot) reloadClientPending(ctx context.Context, fdb forkdb.Store, chatID uuid.UUID, messages []database.ChatMessage) (forkCLIClientPendingCall, error) {
	if err := s.pendingChat(chatID); err != nil {
		return forkCLIClientPendingCall{}, err
	}
	return forkCLIReloadClientPending(ctx, fdb, chatID, messages, func(name string) (string, error) {
		entry, err := s.clientControlEntry(name)
		return entry.Name, err
	})
}

// forkCLIReloadClientPending is the reload of reloadClientPending with the
// last check left to tool: tool gets the name of the row's tool and returns
// the name the client sees, or an error when the tool no longer answers.
func forkCLIReloadClientPending(ctx context.Context, fdb forkdb.Store, chatID uuid.UUID, messages []database.ChatMessage, tool func(name string) (string, error)) (forkCLIClientPendingCall, error) {
	messageID, persisted, err := forkCLIClientPendingOriginal(chatID, messages)
	if err != nil {
		return forkCLIClientPendingCall{}, err
	}
	digest := forkCLIClientPendingDigest(persisted.Input)
	marker, err := fdb.GetChatClientPendingMarker(ctx, forkdb.GetChatClientPendingMarkerParams{ChatID: chatID, AssistantMessageID: messageID})
	if errors.Is(err, sql.ErrNoRows) {
		return forkCLIClientPendingCall{}, xerrors.New("the bash call has no pending marker")
	}
	if err != nil {
		return forkCLIClientPendingCall{}, xerrors.Errorf("get the pending marker: %w", err)
	}
	if marker.ChatID != chatID || marker.AssistantMessageID != messageID || marker.ProviderCallID != persisted.ToolCallID {
		return forkCLIClientPendingCall{}, xerrors.New("the pending marker is for another call")
	}
	if subtle.ConstantTimeCompare(marker.OriginalInputDigest, digest) != 1 {
		return forkCLIClientPendingCall{}, xerrors.New("the pending marker is for another input of the call")
	}
	if marker.PostClaimID.Valid {
		return forkCLIClientPendingCall{}, xerrors.New("the pending call is claimed by a submission")
	}
	row, err := fdb.GetChatClientPendingCall(ctx, forkdb.GetChatClientPendingCallParams{ChatID: chatID, AssistantMessageID: messageID})
	if errors.Is(err, sql.ErrNoRows) {
		return forkCLIClientPendingCall{}, xerrors.New("the bash call has no pending row")
	}
	if err != nil {
		return forkCLIClientPendingCall{}, xerrors.Errorf("get the pending row: %w", err)
	}
	if row.ChatID != chatID || row.AssistantMessageID != messageID || row.ProviderCallID != persisted.ToolCallID {
		return forkCLIClientPendingCall{}, xerrors.New("the pending row is for another call")
	}
	if subtle.ConstantTimeCompare(row.OriginalInputDigest, digest) != 1 {
		return forkCLIClientPendingCall{}, xerrors.New("the pending row is for another input of the call")
	}
	if err := forkdb.ValidateChatClientPendingCallArgs(row.Args); err != nil {
		return forkCLIClientPendingCall{}, err
	}
	name, err := tool(row.ToolName)
	if err != nil {
		return forkCLIClientPendingCall{}, err
	}
	return forkCLIClientPendingCall{
		AssistantMessageID: messageID,
		Client: pendingDynamicToolCall{
			ToolCallID: persisted.ToolCallID,
			ToolName:   name,
			Args:       row.Args,
		},
		Persisted: persisted,
	}, nil
}

// clientControlEntry returns the catalog entry named name when it binds in
// this snapshot and is a control action that its client runs.
func (s *forkCLISnapshot) clientControlEntry(name string) (forkCLICatalogEntry, error) {
	found := -1
	for i, entry := range s.catalog.Entries {
		if entry.Name != name {
			continue
		}
		if found != -1 {
			return forkCLICatalogEntry{}, xerrors.New("the pending row's tool is not unique in this turn")
		}
		found = i
	}
	if found == -1 {
		return forkCLICatalogEntry{}, xerrors.New("the pending row's tool is not in this turn")
	}
	entry := s.catalog.Entries[found]
	i, refusal := s.bind(entry.ID)
	if refusal != nil {
		return forkCLICatalogEntry{}, refusal
	}
	if route, ok := s.controlRoute(i); i != found || !ok || route != forkCLIControlClient {
		return forkCLICatalogEntry{}, xerrors.New("the pending row's tool is not a client tool of this turn")
	}
	return entry, nil
}

// forkCLISameJSON reports whether a and b each hold one JSON value and the
// values are equal, keeping numbers as written. preflightShell refuses a
// bash input with a repeated key or keys that differ only by case, so for
// an admitted input key order and spacing are all that jsonb changes. A
// number that jsonb rewrites, such as 1e2, compares unequal, which binds
// nothing.
func forkCLISameJSON(a, b string) bool {
	decode := func(raw string) (any, bool) {
		decoder := json.NewDecoder(bytes.NewReader([]byte(raw)))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
			return nil, false
		}
		return value, true
	}
	left, ok := decode(a)
	if !ok {
		return false
	}
	right, ok := decode(b)
	return ok && reflect.DeepEqual(left, right)
}
