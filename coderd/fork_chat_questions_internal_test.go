package coderd

// This file is fork code: it covers the secret answer replacement of the
// fork-nested-subagents experiment.

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestSecretAnswerQueuedOrigin checks that only a queued message from the
// user, or a legacy one without an origin, reports a secret answer.
func TestSecretAnswerQueuedOrigin(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{})
	owner := dbgen.User(t, db, database.User{})
	org := dbgen.Organization(t, db, database.Organization{})
	for _, tc := range []struct {
		name   string
		origin codersdk.ChatPartOrigin
		want   bool
	}{
		{name: "Legacy", want: true},
		{name: "User", origin: codersdk.ChatPartOriginUser, want: true},
		{name: "Agent", origin: codersdk.ChatPartOriginAgent},
		{name: "External", origin: codersdk.ChatPartOriginExternal},
		{name: "Unknown", origin: "robot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := testutil.Context(t, testutil.WaitShort)
			chat := dbgen.Chat(t, db, database.Chat{
				OrganizationID:    org.ID,
				OwnerID:           owner.ID,
				LastModelConfigID: model.ID,
			})
			part := codersdk.ChatMessageText(questionAnswerPrefix + "call-secret:\nThe user gave a secret answer.")
			part.Origin = tc.origin
			content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{part})
			require.NoError(t, err)
			_, err = db.InsertChatQueuedMessageWithCreator(ctx, database.InsertChatQueuedMessageWithCreatorParams{
				ChatID:       chat.ID,
				Content:      content.RawMessage,
				CreatedBy:    owner.ID,
				BusyBehavior: database.ChatBusyBehaviorQueue,
			})
			require.NoError(t, err)

			queued, err := secretAnswerQueued(ctx, db, chat.ID, "call-secret")
			require.NoError(t, err)
			require.Equal(t, tc.want, queued)
		})
	}
}

func TestStoreSecretAnswer(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	ctx := testutil.Context(t, testutil.WaitShort)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{})
	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    dbgen.Organization(t, db, database.Organization{}).ID,
		OwnerID:           dbgen.User(t, db, database.User{}).ID,
		LastModelConfigID: model.ID,
	})
	_, err = fdb.UpsertChatDescendantQuestion(ctx, forkdb.UpsertChatDescendantQuestionParams{
		ChatID:     chat.ID,
		ToolCallID: "call-secret",
		Questions:  json.RawMessage(`[{"header": "Token", "secret": true}]`),
	})
	require.NoError(t, err)
	answer := func(value string) forkdb.InsertChatSecretAnswerParams {
		return forkdb.InsertChatSecretAnswerParams{ChatID: chat.ID, ToolCallID: "call-secret", Value: value}
	}
	_, err = storeSecretAnswer(ctx, db, forkdb.InsertChatSecretAnswerParams{ChatID: chat.ID, ToolCallID: "call-old", Value: "stale-value"})
	require.ErrorIs(t, err, errSecretQuestionNotPending, "an answer to an earlier question is not stored")
	reportQueued, err := storeSecretAnswer(ctx, db, answer("first-value"))
	require.NoError(t, err)
	require.False(t, reportQueued)

	reportQueued, err = storeSecretAnswer(ctx, db, answer("second-value"))
	require.NoError(t, err, "no message reports the answer, so a new answer replaces it")
	require.False(t, reportQueued)
	// Delivering the report through the chat's state machine stores the
	// question as answered.
	_, err = fdb.RetireChatDescendantQuestion(ctx, forkdb.RetireChatDescendantQuestionParams{
		ChatID:  chat.ID,
		Visible: true,
		Answers: []string{"call-secret:\nThe user gave a secret answer."},
	})
	require.NoError(t, err)
	_, err = storeSecretAnswer(ctx, db, answer("third-value"))
	require.ErrorIs(t, err, errSecretQuestionNotPending, "a delivered message answers the question")
	answers, err := fdb.GetChatSecretAnswersByChatID(ctx, chat.ID)
	require.NoError(t, err)
	require.Len(t, answers, 1)
	require.Equal(t, "second-value", answers[0].Value)
}
