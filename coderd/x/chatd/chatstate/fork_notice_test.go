package chatstate_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkAppendCoderMessage checks that a message from Coder lands in the
// history of an idle chat without a change to its state or queue, and that
// a running, archived or invalid chat refuses it.
func TestForkAppendCoderMessage(t *testing.T) {
	t.Parallel()
	fixture := newTestFixture(t)

	for _, state := range allExecutionStates {
		if state == chatstate.StateN {
			continue
		}
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			f := *fixture
			f.Pub = newRecordingPubsub()
			ctx := testutil.Context(t, testutil.WaitLong)
			seeded := seedState(t, &f, state)
			base := captureBaseline(ctx, t, &f, seeded)

			message := chatMessage(t, f.Model.ID, database.ChatMessageRoleUser, codersdk.ChatMessageText("from coder"))
			_, err := chatstate.NewChatMachine(f.DB, f.Pub, seeded.chatID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
				return tx.ForkAppendCoderMessage(snapshot, message)
			})

			after, getErr := f.DB.GetChatByID(ctx, seeded.chatID)
			require.NoError(t, getErr)
			require.Equal(t, base.chat.Status, after.Status)
			require.Equal(t, base.chat.Archived, after.Archived)
			require.Equal(t, base.chat.LastError, after.LastError)
			require.Equal(t, base.queueRows, queuedRowsByPosition(ctx, t, &f, seeded.chatID))

			history := activeHistoryIDs(ctx, t, &f, seeded.chatID)
			switch {
			case state.IsRunnable():
				require.ErrorIs(t, err, chatstate.ErrForkChatBusy)
				require.Equal(t, base.historyIDs, history)
				assertNoMutationOrPublish(ctx, t, &f, seeded.chatID, base)
			case state == chatstate.StateInvalid || base.chat.Archived:
				require.Error(t, err)
				require.Equal(t, base.historyIDs, history)
				assertNoMutationOrPublish(ctx, t, &f, seeded.chatID, base)
			default:
				require.NoError(t, err)
				require.Len(t, history, len(base.historyIDs)+1)
				appended := requireChatMessageByID(ctx, t, &f, history[len(history)-1])
				require.Equal(t, database.ChatMessageRoleUser, appended.Role)
				require.False(t, appended.CreatedBy.Valid)
				assertChatMessageText(t, appended, "from coder")
			}
		})
	}
}

// TestForkAppendCoderMessageRejectsOtherMessages checks that only an
// unauthored user message that the model sees passes as a message from
// Coder.
func TestForkAppendCoderMessageRejectsOtherMessages(t *testing.T) {
	t.Parallel()
	f := newTestFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	seeded := seedState(t, f, chatstate.StateW)
	base := captureBaseline(ctx, t, f, seeded)

	coder := func() chatstate.Message {
		return chatMessage(t, f.Model.ID, database.ChatMessageRoleUser, codersdk.ChatMessageText("from coder"))
	}
	owned := coder()
	owned.CreatedBy = uuid.NullUUID{UUID: f.User.ID, Valid: true}
	assistant := coder()
	assistant.Role = database.ChatMessageRoleAssistant
	hidden := coder()
	hidden.Visibility = database.ChatMessageVisibilityUser

	for _, message := range []chatstate.Message{owned, assistant, hidden} {
		_, err := chatstate.NewChatMachine(f.DB, f.Pub, seeded.chatID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
			return tx.ForkAppendCoderMessage(snapshot, message)
		})
		require.Error(t, err)
	}
	require.Equal(t, base.historyIDs, activeHistoryIDs(ctx, t, f, seeded.chatID))
}
