package chatstate_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

// forkHoldMessageCase is the matrix case of a message that a chat in error
// holds: it goes to the queue, and the chat stays in its error.
func forkHoldMessageCase() transitionCaseSpec {
	return transitionCaseSpec{
		transition: chatstate.TransitionSendMessage,
		from:       chatstate.StateE0,
		want:       chatstate.StateE1,
		scenario:   "hold",
		apply: func(_ *testing.T, f *testFixture, tx *chatstate.Tx, _ seededChat, _ chatstate.ExecutionState, result *transitionCaseResult) error {
			var err error
			result.sendMessage, err = tx.SendMessage(chatstate.SendMessageInput{
				Message:      userTextMessage("held", f.User.ID, f.Model.ID),
				BusyBehavior: chatstate.BusyBehaviorQueue,
				MaxQueueSize: codersdk.DefaultChatMaxQueuedMessagesPerChat,
				ForkHold:     true,
			})
			return err
		},
		assert: func(ctx context.Context, t *testing.T, f *testFixture, seeded seededChat, base snapshotBaseline, result transitionCaseResult) {
			after, err := f.DB.GetChatByID(ctx, seeded.chatID)
			require.NoError(t, err)
			require.Equal(t, base.chat.LastError, after.LastError)
			require.Equal(t, base.historyIDs, activeHistoryIDs(ctx, t, f, seeded.chatID))
			require.NotNil(t, result.sendMessage.QueuedMessage)
			require.Equal(t, []int64{result.sendMessage.QueuedMessage.ID}, queuedIDsByPosition(ctx, t, f, seeded.chatID))
		},
	}
}
