package chatstate

// This file is fork code: it lets fork features post a notice into a chat's
// history, which upstream has no transition for.

import (
	"database/sql"

	"github.com/sqlc-dev/pqtype"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
)

// ErrForkChatNotIdle is the error of [Tx.ForkStartUnauthoredTurn] for a chat
// that runs, waits for a client tool, holds queued messages or is archived.
var ErrForkChatNotIdle = xerrors.New("the chat is not idle")

// ForkAppendNotice appends message, a user-visible system notice, to the
// chat's history. It changes neither the execution state nor the archived
// flag, so it starts no turn and works on an archived chat.
func (tx *Tx) ForkAppendNotice(message Message) error {
	if message.Role != database.ChatMessageRoleSystem || message.Visibility != database.ChatMessageVisibilityUser {
		return xerrors.New("a notice must be a user-visible system message")
	}
	_, err := tx.insertMessages([]Message{message})
	return err
}

// ForkStartUnauthoredTurn appends messages that no person wrote and starts a
// turn, as a user message does in W or E0. Any other state returns
// ErrForkChatNotIdle and writes nothing, so the messages never land between
// a tool call and its result or ahead of queued user messages.
func (tx *Tx) ForkStartUnauthoredTurn(messages []Message) ([]database.ChatMessage, error) {
	if len(messages) == 0 {
		return nil, xerrors.New("no messages to append")
	}
	for _, m := range messages {
		if m.CreatedBy.Valid {
			return nil, xerrors.New("an unauthored message must not name its author")
		}
	}
	chat, from, err := tx.readState()
	if err != nil {
		return nil, err
	}
	if from != StateW && from != StateE0 {
		return nil, ErrForkChatNotIdle
	}
	cancels, err := synthesizePendingToolCancellations(tx.ctx, tx.store, chat, "Tool execution interrupted by a new message", false)
	if err != nil {
		return nil, err
	}
	inserted, err := tx.insertMessages(append(cancels, messages...))
	if err != nil {
		return nil, err
	}
	if _, err := tx.applyExecutionState(executionStateUpdate{
		Status:                   database.ChatStatusRunning,
		Archived:                 false,
		WorkerID:                 chat.WorkerID,
		RunnerID:                 chat.RunnerID,
		LastError:                pqtype.NullRawMessage{},
		RequiresActionDeadlineAt: sql.NullTime{},
	}); err != nil {
		return nil, xerrors.Errorf("set running: %w", err)
	}
	return inserted, nil
}
