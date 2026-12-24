package chatd

import (
	"context"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
)

// completeClientPending answers the client control action that
// enterClientPending parked with the results its client submitted. pending
// is the call that reloadClientPending rebuilt for chatID and showed the
// client. In one machine.Update it refuses an archived chat, as
// SubmitToolResults does, and completes through chatstate's
// ForkCompleteClientPending with the binding of pending: its assistant
// message, provider call ID, the digest of its persisted input, the name of
// the dynamic tool and its args. So a row that changed since the reload, a
// missing row and any result that is not one result for that call fail
// with no write, and the row, the result and the state commit or roll back
// together. modelConfigID defaults to the chat's last model config. It runs
// no hook. submitClientPending calls it when hooks are disabled.
func completeClientPending(ctx context.Context, machine *chatstate.ChatMachine, chatID uuid.UUID, pending forkCLIClientPendingCall, createdBy, modelConfigID uuid.UUID, results []chatstate.ToolResultInput) (database.Chat, error) {
	return machine.Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
		locked := snapshot.Chat
		if locked.Archived {
			return ErrChatArchived
		}
		if modelConfigID == uuid.Nil {
			modelConfigID = locked.LastModelConfigID
		}
		if _, err := tx.ForkCompleteClientPending(chatstate.ForkCompleteClientPendingInput{
			Snapshot:            snapshot,
			CreatedBy:           createdBy,
			ModelConfigID:       modelConfigID,
			ChatID:              chatID,
			AssistantMessageID:  pending.AssistantMessageID,
			ProviderCallID:      pending.Client.ToolCallID,
			OriginalInputDigest: forkCLIClientPendingDigest(pending.Persisted.Input),
			ToolName:            pending.Client.ToolName,
			Args:                pending.Client.Args,
			Results:             results,
		}); err != nil {
			return xerrors.Errorf("tx.ForkCompleteClientPending: %w", err)
		}
		return nil
	})
}
