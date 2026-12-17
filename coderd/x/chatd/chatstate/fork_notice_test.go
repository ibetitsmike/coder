package chatstate_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkStartUnauthoredTurn checks that an unauthored turn starts only
// from an idle chat, stores no author and writes nothing otherwise.
func TestForkStartUnauthoredTurn(t *testing.T) {
	t.Parallel()

	unauthored := func(t *testing.T, f *testFixture) []chatstate.Message {
		t.Helper()
		raw, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText("outcome")})
		require.NoError(t, err)
		message := func(role database.ChatMessageRole, visibility database.ChatMessageVisibility) chatstate.Message {
			return chatstate.Message{
				Role:           role,
				Content:        raw,
				Visibility:     visibility,
				ContentVersion: chatprompt.CurrentContentVersion,
				ModelConfigID:  uuid.NullUUID{UUID: f.Model.ID, Valid: true},
			}
		}
		return []chatstate.Message{
			message(database.ChatMessageRoleUser, database.ChatMessageVisibilityModel),
			message(database.ChatMessageRoleSystem, database.ChatMessageVisibilityUser),
		}
	}
	start := func(t *testing.T, f *testFixture, chatID uuid.UUID, messages []chatstate.Message) ([]database.ChatMessage, error) {
		t.Helper()
		ctx := testutil.Context(t, testutil.WaitShort)
		var inserted []database.ChatMessage
		_, err := chatstate.NewChatMachine(f.DB, f.Pub, chatID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
			var err error
			inserted, err = tx.ForkStartUnauthoredTurn(messages)
			return err
		})
		return inserted, err
	}
	history := func(t *testing.T, f *testFixture, chatID uuid.UUID) []database.ChatMessage {
		t.Helper()
		messages, err := f.DB.GetChatMessagesByChatID(testutil.Context(t, testutil.WaitShort), database.GetChatMessagesByChatIDParams{ChatID: chatID})
		require.NoError(t, err)
		return messages
	}

	for _, state := range []chatstate.ExecutionState{chatstate.StateW, chatstate.StateE0} {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			f := newTestFixture(t)
			chatID := seedState(t, f, state).chatID
			inserted, err := start(t, f, chatID, unauthored(t, f))
			require.NoError(t, err)
			require.Len(t, inserted, 2)
			for _, m := range inserted {
				require.False(t, m.CreatedBy.Valid, "an unauthored message has no author")
			}
			ctx := testutil.Context(t, testutil.WaitShort)
			require.Equal(t, database.ChatStatusRunning, f.readChat(ctx, t, chatID).Status)
		})
	}

	for _, state := range []chatstate.ExecutionState{chatstate.StateR0, chatstate.StateE1, chatstate.StateA0, chatstate.StateP, chatstate.StateXW} {
		t.Run("NotIdle"+string(state), func(t *testing.T) {
			t.Parallel()
			f := newTestFixture(t)
			chatID := seedState(t, f, state).chatID
			before := history(t, f, chatID)
			_, err := start(t, f, chatID, unauthored(t, f))
			require.ErrorIs(t, err, chatstate.ErrForkChatNotIdle)
			require.Equal(t, before, history(t, f, chatID))
			ctx := testutil.Context(t, testutil.WaitShort)
			require.Equal(t, state, f.classify(ctx, t, chatID))
		})
	}

	t.Run("Authored", func(t *testing.T) {
		t.Parallel()
		f := newTestFixture(t)
		chatID := seedState(t, f, chatstate.StateW).chatID
		before := history(t, f, chatID)
		messages := unauthored(t, f)
		messages[0].CreatedBy = uuid.NullUUID{UUID: f.User.ID, Valid: true}
		_, err := start(t, f, chatID, messages)
		require.ErrorContains(t, err, "must not name its author")
		require.Equal(t, before, history(t, f, chatID))
		ctx := testutil.Context(t, testutil.WaitShort)
		require.Equal(t, chatstate.StateW, f.classify(ctx, t, chatID))
	})
}
