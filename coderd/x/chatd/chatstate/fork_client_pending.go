package chatstate

// This file is fork code: it parks a chat in requires_action on the pending
// row of a client control action (#724). chatd's enterClientPending calls it
// in the transaction that inserts the row, and nothing at runtime calls that
// yet.

import (
	"database/sql"
	"errors"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// ForkEnterClientPending is [Tx.EnterRequiresAction] for a client control
// action. The history holds that action as a bash call, which
// pendingDynamicToolCallIDs does not count, so EnterRequiresAction refuses
// it. This entry counts no dynamic tool instead: the last live assistant
// message of the chat must have a row in chat_client_pending_calls, and the
// provider call of that row must be the only outstanding tool call of the
// message. Only that row opens it, so a chat with no row, a dynamic call or
// a second call is refused. It applies the transition matrix, the database
// deadline and the execution state of EnterRequiresAction.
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

// forkClientPendingOutstanding reports whether the last live assistant
// message of chat has a pending client row whose provider call is the only
// outstanding tool call of the message.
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
	calls, err := outstandingToolCalls(tx.ctx, tx.store, chat, false)
	if err != nil {
		return false, err
	}
	if len(calls) != 1 {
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
	return row.ProviderCallID == calls[0].ToolCallID, nil
}
