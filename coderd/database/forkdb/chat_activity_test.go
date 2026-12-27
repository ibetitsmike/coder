package forkdb_test

import (
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

func TestGetChatActivityByChatIDs(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	agentID := uuid.New()
	exec := func(query string, args ...any) {
		_, err := sqlDB.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	// watch adds a wake-up of chat that watches process on the shared agent,
	// or a pull request without one.
	watch := func(chat database.Chat, process string) {
		arg := forkdb.InsertChatWakeupWatchParams{
			ID: uuid.New(), WakeupID: insertEventsWakeup(ctx, t, fdb, chat).ID,
			Kind:           forkdb.ChatWakeupWatchKindPullRequest,
			PullRequestUrl: sql.NullString{String: "https://github.com/o/r/pull/1", Valid: true},
			Spec:           json.RawMessage(`{}`), CreatedAt: dbtime.Now(),
		}
		if process != "" {
			arg.Kind, arg.PullRequestUrl = forkdb.ChatWakeupWatchKindProcess, sql.NullString{}
			arg.AgentID = uuid.NullUUID{UUID: agentID, Valid: true}
			arg.ProcessID = sql.NullString{String: process, Valid: true}
		}
		_, err := fdb.InsertChatWakeupWatch(ctx, arg)
		require.NoError(t, err)
	}
	watchThen := func(chat database.Chat, set string) {
		watch(chat, "a")
		exec("UPDATE chat_wakeup_watches SET "+set+" WHERE chat_id = $1", chat.ID)
	}
	ask := func(chat database.Chat) {
		_, err := fdb.UpsertChatDescendantQuestion(ctx, forkdb.UpsertChatDescendantQuestionParams{
			ChatID: chat.ID, ToolCallID: "call", Questions: json.RawMessage(`[]`),
		})
		require.NoError(t, err)
	}

	type row = forkdb.GetChatActivityByChatIDsRow
	want, got := map[string]row{}, map[string]row{}
	names := map[uuid.UUID]string{}
	var ids []uuid.UUID
	for _, tc := range []struct {
		name  string
		setup func(chat database.Chat)
		want  row // Zero for a chat without a row.
	}{
		{"Idle", func(database.Chat) {}, row{}},
		{"Commands", func(c database.Chat) { watch(c, "a"); watch(c, "b") }, row{BackgroundCommands: 2, WaitsForEvents: true}},
		// A resumed wake-up can watch a process that a newer one watches too.
		{"SameCommandTwice", func(c database.Chat) { watch(c, "a"); watch(c, "a") }, row{BackgroundCommands: 1, WaitsForEvents: true}},
		{"OutputMatched", func(c database.Chat) { watchThen(c, `fired_payload = '{"matched":1}'`) }, row{BackgroundCommands: 1, WaitsForEvents: true}},
		// The chat is about to wake for the event, so it still waits.
		{"Exited", func(c database.Chat) { watchThen(c, `fired_payload = '{"exit":{"code":0}}'`) }, row{WaitsForEvents: true}},
		{"Lost", func(c database.Chat) { watchThen(c, `fired_payload = '{"lost":{"reason":"r"}}'`) }, row{WaitsForEvents: true}},
		{"Delivered", func(c database.Chat) { watchThen(c, "delivered_at = now()") }, row{}},
		{"PausedWakeup", func(c database.Chat) {
			watch(c, "a")
			exec("UPDATE chat_wakeups SET status = 'paused' WHERE chat_id = $1", c.ID)
		}, row{}},
		{"PullRequest", func(c database.Chat) { watch(c, "") }, row{WaitsForEvents: true}},
		{"Question", ask, row{AsksQuestion: true}},
		{"AnsweredQuestion", func(c database.Chat) {
			ask(c)
			exec("UPDATE chat_descendant_questions SET answered_at = now(), answered_by = 'message' WHERE chat_id = $1", c.ID)
		}, row{}},
		{"QuestionAndCommand", func(c database.Chat) { ask(c); watch(c, "a") }, row{BackgroundCommands: 1, WaitsForEvents: true, AsksQuestion: true}},
	} {
		chat := wakeupTestChat(t, db)
		tc.setup(chat)
		ids, names[chat.ID] = append(ids, chat.ID), tc.name
		if tc.want != (row{}) {
			tc.want.ChatID = chat.ID
			want[tc.name] = tc.want
		}
	}
	// Chats that the caller did not ask for have no row.
	watch(wakeupTestChat(t, db), "a")
	ask(wakeupTestChat(t, db))

	rows, err := fdb.GetChatActivityByChatIDs(ctx, ids)
	require.NoError(t, err)
	for _, r := range rows {
		got[names[r.ChatID]] = r
	}
	require.Len(t, rows, len(want))
	require.Equal(t, want, got)
}
