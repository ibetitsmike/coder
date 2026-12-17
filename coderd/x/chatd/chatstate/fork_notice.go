package chatstate

// This file is fork code: it lets fork features post a notice into a chat's
// history, which upstream has no transition for.

import (
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
)

// ErrForkChatBusy reports a chat that runs a turn, whose history must not
// change under it.
var ErrForkChatBusy = xerrors.New("the chat is running a turn")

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

// ForkAppendCoderMessage appends message, a user message that no user
// wrote, to the history of the chat in snapshot, so the model sees it on
// the next turn. It changes neither the execution state nor the queue, so
// it starts, steers and resumes nothing. It returns ErrForkChatBusy while a
// turn runs.
func (tx *Tx) ForkAppendCoderMessage(snapshot *ChatSnapshot, message Message) error {
	if message.Role != database.ChatMessageRoleUser || message.CreatedBy.Valid || message.Visibility != database.ChatMessageVisibilityBoth {
		return xerrors.New("a Coder message must be an unauthored user message that the model sees")
	}
	switch state := snapshot.State(); {
	case state.IsRunnable():
		return ErrForkChatBusy
	case state == StateInvalid || snapshot.Chat.Archived:
		return xerrors.Errorf("cannot append a Coder message in state %s", state)
	}
	_, err := tx.insertMessages([]Message{message})
	return err
}
