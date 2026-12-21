package chatd

import (
	"context"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
)

// claimClientPending claims the client control action that
// enterClientPending parked for one submission, before its post_tool_use
// hooks run. pending is the call that reloadClientPending rebuilt for
// chatID. In one machine.Update it refuses an archived chat, as
// SubmitToolResults does, and claims through chatstate's
// ForkClaimClientPending with a new server generated ID and the binding of
// pending. It returns the claim ID only when that Update returned nil: an
// ID handed out inside the callback does not prove the commit, so on any
// error, including one that leaves the commit unknown, the caller must not
// dispatch the hooks. It publishes no watch event and has no caller yet.
func claimClientPending(ctx context.Context, machine *chatstate.ChatMachine, chatID uuid.UUID, pending forkCLIClientPendingCall) (uuid.UUID, database.Chat, error) {
	claimID := uuid.New()
	chat, err := machine.Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
		if snapshot.Chat.Archived {
			return ErrChatArchived
		}
		if err := tx.ForkClaimClientPending(chatstate.ForkClaimClientPendingInput{
			Snapshot:            snapshot,
			ChatID:              chatID,
			AssistantMessageID:  pending.AssistantMessageID,
			ProviderCallID:      pending.Client.ToolCallID,
			OriginalInputDigest: forkCLIClientPendingDigest(pending.Persisted.Input),
			ToolName:            pending.Client.ToolName,
			Args:                pending.Client.Args,
			ClaimID:             claimID,
		}); err != nil {
			return xerrors.Errorf("tx.ForkClaimClientPending: %w", err)
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, database.Chat{}, err
	}
	return claimID, chat, nil
}

// finishClientPending answers the client control action that
// claimClientPending claimed under claimID. In one machine.Update it
// refuses an archived chat and finishes through chatstate's
// ForkFinishClientPending with the binding of pending, the results of the
// client and hookEffects, the messages of the post_tool_use hooks that
// ran. A valid lastError parks the chat in error, with the effects of the
// hooks that ran before it. A missing row, no claim, another claim and a
// call that a cancellation already closed fail with no write. modelConfigID
// defaults to the chat's last model config. It runs no hook, publishes no
// watch event and has no caller yet.
func finishClientPending(ctx context.Context, machine *chatstate.ChatMachine, chatID uuid.UUID, pending forkCLIClientPendingCall, claimID, createdBy, modelConfigID uuid.UUID, results []chatstate.ToolResultInput, hookEffects []chatstate.Message, lastError pqtype.NullRawMessage) (database.Chat, error) {
	return machine.Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
		locked := snapshot.Chat
		if locked.Archived {
			return ErrChatArchived
		}
		if modelConfigID == uuid.Nil {
			modelConfigID = locked.LastModelConfigID
		}
		if _, err := tx.ForkFinishClientPending(chatstate.ForkFinishClientPendingInput{
			Snapshot:            snapshot,
			CreatedBy:           createdBy,
			ModelConfigID:       modelConfigID,
			ChatID:              chatID,
			AssistantMessageID:  pending.AssistantMessageID,
			ProviderCallID:      pending.Client.ToolCallID,
			OriginalInputDigest: forkCLIClientPendingDigest(pending.Persisted.Input),
			ToolName:            pending.Client.ToolName,
			Args:                pending.Client.Args,
			ClaimID:             claimID,
			Results:             results,
			HookEffects:         hookEffects,
			LastError:           lastError,
		}); err != nil {
			return xerrors.Errorf("tx.ForkFinishClientPending: %w", err)
		}
		return nil
	})
}
