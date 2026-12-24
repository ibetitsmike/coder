package chatstate

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
)

// ErrToolResultsMessageMismatch means the assistant message that a tool
// results submission names is not the one the results would answer.
var ErrToolResultsMessageMismatch = xerrors.New("tool results answer another assistant message")

// ForkCheckToolResultsMessage refuses a tool results submission that names
// an assistant message other than the one its results would answer: the last
// assistant message of the chat, whatever its visibility, the message that
// [Tx.CompleteRequiresAction] validates the results against. A nil ID skips
// the check, so an old client keeps the provider ID reuse gap across steps.
// SubmitToolResults calls it in the read snapshot before any post_tool_use
// hook and again under the chat lock before any write. A chat without an
// assistant message refuses any ID.
func ForkCheckToolResultsMessage(ctx context.Context, store database.Store, chatID uuid.UUID, assistantMessageID *int64) error {
	if assistantMessageID == nil {
		return nil
	}
	last, err := store.GetLastChatMessageByRole(ctx, database.GetLastChatMessageByRoleParams{
		ChatID: chatID,
		Role:   database.ChatMessageRoleAssistant,
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return xerrors.Errorf("get last assistant message: %w", err)
	case last.ID == *assistantMessageID:
		return nil
	}
	return xerrors.Errorf("assistant message %d: %w", *assistantMessageID, ErrToolResultsMessageMismatch)
}
