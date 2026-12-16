package chatd

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/database/forkdb/forkdbmock"
	"github.com/coder/coder/v2/coderd/notifications"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

func TestNotifyUserTool(t *testing.T) {
	t.Parallel()
	f := newWorkerTestFixture(t)
	ctx := chatdTestContext(t)
	chat := f.createWakeupChat(t)
	other := f.createWakeupChat(t)

	mClock := quartz.NewMock(t)
	mClock.Set(wakeupTestSlot)
	server := newUnstartedServer(t, f.pubsub, f.db, withInternalTestServerClock(mClock))
	server.experiments = codersdk.Experiments{codersdk.ExperimentForkChatWakeups}
	useStoreEnqueuer(t, f, server, mClock)
	notify := func(chat database.Chat, args notifyUserArgs, wantError bool) string {
		t.Helper()
		tools, err := server.appendForkTools(ctx, nil, chat, chat.LastModelConfigID)
		require.NoError(t, err)
		return runChatTodoTool(workspacesdk.WithToolCallID(ctx, uuid.New()), t, tools, notifyUserToolName, args, wantError)
	}

	require.JSONEq(t, `{"sent": true}`, notify(chat, notifyUserArgs{Title: "CI", Message: "The build is green."}, false))
	notify(chat, notifyUserArgs{Message: "Uses the chat title."}, false)
	require.ElementsMatch(t, []inboxNotification{
		{ChatID: chat.ID.String(), Title: "CI", Message: "The build is green."},
		{ChatID: chat.ID.String(), Title: chat.Title, Message: "Uses the chat title."},
	}, f.inboxNotifications(t, chat.OwnerID))

	require.Contains(t, notify(chat, notifyUserArgs{Title: "x", Message: "  "}, true), "message is required")

	for i := range maxChatUserNotificationsPerHour - 2 {
		notify(chat, notifyUserArgs{Message: fmt.Sprintf("update %d", i)}, false)
	}
	require.Equal(t, "notification limit reached: at most 10 per chat per hour",
		notify(chat, notifyUserArgs{Message: "one too many"}, true))
	notify(other, notifyUserArgs{Message: "another chat has its own limit"}, false)

	// The limit counts the fork's own records, not notification_messages,
	// so dropping the sent messages does not lift it.
	_, err := f.sqlDB.ExecContext(ctx, "DELETE FROM notification_messages WHERE user_id = $1", chat.OwnerID)
	require.NoError(t, err)
	require.Equal(t, "notification limit reached: at most 10 per chat per hour",
		notify(chat, notifyUserArgs{Message: "still limited"}, true))

	// The server's background tickers keep the mock clock from jumping an
	// hour, so the records move an hour back instead.
	_, err = f.sqlDB.ExecContext(ctx, "UPDATE chat_user_notifications SET created_at = created_at - interval '1 hour 1 second' WHERE chat_id = $1", chat.ID)
	require.NoError(t, err)
	notify(chat, notifyUserArgs{Message: "an hour later"}, false)
	require.Equal(t, []inboxNotification{
		{ChatID: chat.ID.String(), Title: chat.Title, Message: "an hour later"},
	}, f.inboxNotifications(t, chat.OwnerID))

	// A chat title may be longer than a notification title, so the default
	// is cut to the limit on a rune boundary.
	long := f.createWakeupChat(t)
	long.Title = strings.Repeat("é", 100)
	notify(long, notifyUserArgs{Message: "long title"}, false)
	require.Contains(t, f.inboxNotifications(t, long.OwnerID),
		inboxNotification{ChatID: long.ID.String(), Title: strings.Repeat("é", maxNotificationTitleBytes/2), Message: "long title"})

	// Parallel calls in one step would all count the same notifications and
	// could pass the limit together.
	tools, err := server.appendForkTools(ctx, nil, chat, chat.LastModelConfigID)
	require.NoError(t, err)
	idx := slices.IndexFunc(tools, func(tool fantasy.AgentTool) bool { return tool.Info().Name == notifyUserToolName })
	require.GreaterOrEqual(t, idx, 0)
	serial, ok := tools[idx].(interface{ SerialToolCalls() bool })
	require.True(t, ok && serial.SerialToolCalls(), "notify_user calls must run one at a time")

	system, err := f.db.GetUserByID(ctx, database.PrebuildsSystemUserID)
	require.NoError(t, err)
	require.True(t, system.IsSystem)
	res, err := chatstate.CreateChat(ctx, f.db, f.pubsub, chatstate.CreateChatInput{
		OrganizationID:    f.org.ID,
		OwnerID:           system.ID,
		LastModelConfigID: f.model.ID,
		Title:             "system chat",
		ClientType:        database.ChatClientTypeApi,
		InitialStatus:     database.ChatStatusWaiting,
		InitialMessages: []chatstate.Message{
			userTextMessage(t, "hello", system.ID, f.model.ID),
		},
	})
	require.NoError(t, err)
	require.Contains(t, notify(res.Chat, notifyUserArgs{Message: "hi"}, true), "system user")
	require.Empty(t, f.inboxNotifications(t, system.ID))
}

// TestNotifyUserReplay replays notify_user steps on a replica whose clock
// reads a later time, as after a worker restart. A replay sends nothing,
// charges no quota and returns the first result, on the same day, across
// midnight UTC and at the hourly limit. A replay of a call whose first run
// stopped before the mark reports an unknown outcome and sends nothing. Two
// calls with the same content in one step both send, and calls without a
// unique provider ID are refused.
func TestNotifyUserReplay(t *testing.T) {
	t.Parallel()

	type replayFixture struct {
		f    *workerTestFixture
		chat database.Chat
	}
	setup := func(t *testing.T) replayFixture {
		t.Helper()
		f := newWorkerTestFixture(t)
		return replayFixture{f: f, chat: f.createWakeupChat(t)}
	}
	// replicaTools returns the tools of a new replica whose clock reads at.
	replicaTools := func(t *testing.T, rf replayFixture, at time.Time) []fantasy.AgentTool {
		t.Helper()
		mClock := quartz.NewMock(t)
		mClock.Set(at)
		server := newUnstartedServer(t, rf.f.pubsub, rf.f.db, withInternalTestServerClock(mClock))
		server.experiments = codersdk.Experiments{codersdk.ExperimentForkChatWakeups}
		useStoreEnqueuer(t, rf.f, server, mClock)
		tools, err := server.appendForkTools(chatdTestContext(t), nil, rf.chat, rf.chat.LastModelConfigID)
		require.NoError(t, err)
		return tools
	}
	runStep := func(t *testing.T, rf replayFixture, at time.Time, messageID int64, calls []fantasy.ToolCallContent) []fantasy.ToolResultContent {
		t.Helper()
		return forkExecuteToolStep(chatdTestContext(t), t, replicaTools(t, rf, at), rf.chat.ID, messageID, calls)
	}
	call := func(id string) fantasy.ToolCallContent {
		return fantasy.ToolCallContent{ToolCallID: id, ToolName: notifyUserToolName, Input: `{"message":"The build is green."}`}
	}
	sent := func(t *testing.T, rf replayFixture) int {
		t.Helper()
		return len(rf.f.inboxNotifications(t, rf.chat.OwnerID))
	}
	charged := func(t *testing.T, rf replayFixture) int {
		t.Helper()
		var n int
		require.NoError(t, rf.f.sqlDB.QueryRowContext(chatdTestContext(t),
			"SELECT count(*) FROM chat_user_notifications WHERE chat_id = $1", rf.chat.ID).Scan(&n))
		return n
	}
	requireSent := func(t *testing.T, results []fantasy.ToolResultContent) {
		t.Helper()
		for _, tr := range results {
			text, ok := tr.Result.(fantasy.ToolResultOutputContentText)
			require.True(t, ok, "%s failed: %v", tr.ToolCallID, tr.Result)
			require.JSONEq(t, `{"sent": true}`, text.Text)
		}
	}
	requireUnknown := func(t *testing.T, results []fantasy.ToolResultContent) {
		t.Helper()
		require.Len(t, results, 1)
		out, ok := results[0].Result.(fantasy.ToolResultOutputContentError)
		require.True(t, ok, "a replay of an unmarked call must not report sent: %v", results[0].Result)
		require.ErrorContains(t, out.Error, errNotifyUserOutcomeUnknown.Error())
	}
	// crashBeforeMark clears the mark of every call of the chat, as a crash
	// of the first run between its insert and its mark leaves the row.
	crashBeforeMark := func(t *testing.T, rf replayFixture) {
		t.Helper()
		_, err := rf.f.sqlDB.ExecContext(chatdTestContext(t), "UPDATE chat_user_notifications SET sent_at = NULL WHERE chat_id = $1", rf.chat.ID)
		require.NoError(t, err)
	}
	// runConcurrently runs one call on two replicas at once.
	runConcurrently := func(t *testing.T, rf replayFixture, messageID int64, tc fantasy.ToolCallContent) []fantasy.ToolResponse {
		t.Helper()
		ctx := chatdTestContext(t)
		callID, ok := chattool.ToolCallIDs(rf.chat.ID, messageID, []fantasy.ToolCallContent{tc})[tc.ToolCallID]
		require.True(t, ok)
		var tools []fantasy.AgentTool
		for range 2 {
			tool := findToolByName(replicaTools(t, rf, wakeupTestSlot), notifyUserToolName)
			require.NotNil(t, tool)
			tools = append(tools, tool)
		}
		start := make(chan struct{})
		responses := make([]fantasy.ToolResponse, len(tools))
		errs := make([]error, len(tools))
		var wg sync.WaitGroup
		for i, tool := range tools {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				responses[i], errs[i] = tool.Run(workspacesdk.WithToolCallID(ctx, callID),
					fantasy.ToolCall{ID: tc.ToolCallID, Name: notifyUserToolName, Input: tc.Input})
			}()
		}
		close(start)
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		return responses
	}

	t.Run("SameDay", func(t *testing.T) {
		t.Parallel()
		rf := setup(t)
		step := []fantasy.ToolCallContent{call("call_a"), call("call_b")}
		first := runStep(t, rf, wakeupTestSlot, 300, step)
		requireSent(t, first)
		require.Equal(t, 2, sent(t, rf), "identical content in two calls sends twice")

		replay := runStep(t, rf, wakeupTestSlot.Add(2*time.Minute), 300, step)
		require.Equal(t, first, replay, "a replay returns the first results")
		require.Equal(t, 2, sent(t, rf), "a replay in a later minute sends nothing")
		require.Equal(t, 2, charged(t, rf), "a replay charges no quota")

		requireSent(t, runStep(t, rf, wakeupTestSlot.Add(3*time.Minute), 301, []fantasy.ToolCallContent{call("call_a")}))
		require.Equal(t, 3, sent(t, rf), "a provider call ID reused in a later step is a new call")
	})

	t.Run("AcrossMidnight", func(t *testing.T) {
		t.Parallel()
		rf := setup(t)
		beforeMidnight := time.Date(2026, 5, 29, 23, 59, 0, 0, time.UTC)
		step := []fantasy.ToolCallContent{call("call_a")}
		first := runStep(t, rf, beforeMidnight, 400, step)
		requireSent(t, first)

		replay := runStep(t, rf, beforeMidnight.Add(2*time.Minute), 400, step)
		require.Equal(t, first, replay, "a replay after midnight returns the first result")
		require.Equal(t, 1, sent(t, rf), "a replay after midnight UTC sends nothing")
		require.Equal(t, 1, charged(t, rf), "a replay after midnight charges no quota")
	})

	t.Run("AtLimit", func(t *testing.T) {
		t.Parallel()
		rf := setup(t)
		for i := range maxChatUserNotificationsPerHour - 1 {
			requireSent(t, runStep(t, rf, wakeupTestSlot, int64(500+i), []fantasy.ToolCallContent{call("call_a")}))
		}
		step := []fantasy.ToolCallContent{call("call_last")}
		first := runStep(t, rf, wakeupTestSlot.Add(time.Minute), 600, step)
		requireSent(t, first)
		require.Equal(t, maxChatUserNotificationsPerHour, charged(t, rf))

		replay := runStep(t, rf, wakeupTestSlot.Add(2*time.Minute), 600, step)
		require.Equal(t, first, replay, "a replay at the limit returns the first result, not the limit error")
		require.Equal(t, maxChatUserNotificationsPerHour, sent(t, rf))
		require.Equal(t, maxChatUserNotificationsPerHour, charged(t, rf), "a replay at the limit charges no quota")
	})

	t.Run("CrashAfterEnqueueAcrossMidnight", func(t *testing.T) {
		t.Parallel()
		rf := setup(t)
		beforeMidnight := time.Date(2026, 5, 29, 23, 59, 0, 0, time.UTC)
		step := []fantasy.ToolCallContent{call("call_a")}
		requireSent(t, runStep(t, rf, beforeMidnight, 800, step))
		crashBeforeMark(t, rf)

		// The enqueuer dedupes per UTC day, so an enqueue on the next day
		// would deliver again. The replay does not enqueue.
		requireUnknown(t, runStep(t, rf, beforeMidnight.Add(2*time.Minute), 800, step))
		require.Equal(t, 1, sent(t, rf), "a replay after midnight of a queued send sends nothing again")
		require.Equal(t, 1, charged(t, rf))
		requireUnknown(t, runStep(t, rf, beforeMidnight.Add(3*time.Minute), 800, step))
		require.Equal(t, 1, sent(t, rf), "a second replay sends nothing either")
	})

	t.Run("CrashBeforeEnqueue", func(t *testing.T) {
		t.Parallel()
		rf := setup(t)
		ctx := chatdTestContext(t)
		step := []fantasy.ToolCallContent{call("call_a")}
		requireSent(t, runStep(t, rf, wakeupTestSlot, 810, step))
		// A crash after the insert and before the enqueue leaves the row
		// and no message. The replay cannot tell this from a crash after
		// the enqueue, so it does not send.
		crashBeforeMark(t, rf)
		_, err := rf.f.sqlDB.ExecContext(ctx, "DELETE FROM notification_messages WHERE user_id = $1", rf.chat.OwnerID)
		require.NoError(t, err)

		requireUnknown(t, runStep(t, rf, wakeupTestSlot.Add(time.Minute), 810, step))
		require.Zero(t, sent(t, rf), "a replay with an unknown outcome sends nothing")
		require.Equal(t, 1, charged(t, rf), "a replay charges no quota")
		var marked bool
		require.NoError(t, rf.f.sqlDB.QueryRowContext(ctx,
			"SELECT sent_at IS NOT NULL FROM chat_user_notifications WHERE chat_id = $1", rf.chat.ID).Scan(&marked))
		require.False(t, marked, "a replay does not mark a call it did not send")
	})

	t.Run("ReplayAfterPurge", func(t *testing.T) {
		t.Parallel()
		rf := setup(t)
		ctx := chatdTestContext(t)
		step := []fantasy.ToolCallContent{call("call_a")}
		first := runStep(t, rf, wakeupTestSlot, 830, step)
		requireSent(t, first)

		// A chat that failed between the commit of a step and the commit of
		// its results keeps the call unanswered, and a compaction request
		// runs the call again however much later it comes. The purge keeps
		// the record of the call, so that replay sends nothing.
		_, err := rf.f.sqlDB.ExecContext(ctx,
			"UPDATE chat_user_notifications SET created_at = now() - interval '400 days' WHERE chat_id = $1", rf.chat.ID)
		require.NoError(t, err)
		fdb, err := forkdb.From(rf.f.db)
		require.NoError(t, err)
		_, err = fdb.DeleteOldChatUserNotifications(ctx, 100)
		require.NoError(t, err)

		replay := runStep(t, rf, wakeupTestSlot.Add(400*24*time.Hour), 830, step)
		require.Equal(t, first, replay, "a replay after the purge returns the first result")
		require.Equal(t, 1, sent(t, rf), "a replay after the purge sends nothing")
	})

	t.Run("SimultaneousRuns", func(t *testing.T) {
		t.Parallel()
		rf := setup(t)
		var sentResults int
		for _, resp := range runConcurrently(t, rf, 820, call("call_a")) {
			if !resp.IsError {
				require.JSONEq(t, `{"sent": true}`, resp.Content)
				sentResults++
				continue
			}
			// The run that lost the insert saw the row before the winner
			// marked it.
			require.Contains(t, resp.Content, errNotifyUserOutcomeUnknown.Error())
		}
		require.GreaterOrEqual(t, sentResults, 1, "the run that recorded the call reports sent")
		require.Equal(t, 1, sent(t, rf), "two runs of one call send once")
		require.Equal(t, 1, charged(t, rf), "two runs of one call record one row")
	})

	t.Run("SimultaneousReplay", func(t *testing.T) {
		t.Parallel()
		rf := setup(t)
		step := []fantasy.ToolCallContent{call("call_a")}
		requireSent(t, runStep(t, rf, wakeupTestSlot, 830, step))
		crashBeforeMark(t, rf)
		for _, resp := range runConcurrently(t, rf, 830, step[0]) {
			require.True(t, resp.IsError, "a replay of an unmarked call must not report sent: %s", resp.Content)
			require.Contains(t, resp.Content, errNotifyUserOutcomeUnknown.Error())
		}
		require.Equal(t, 1, sent(t, rf), "two replays of a crashed call send nothing again")
		require.Equal(t, 1, charged(t, rf), "two replays of a crashed call record one row")
	})

	t.Run("RepeatedProviderID", func(t *testing.T) {
		t.Parallel()
		rf := setup(t)
		// Two calls of a step with one provider ID get no tool-call ID, so
		// a replay could not tell them apart. Both are refused.
		results := runStep(t, rf, wakeupTestSlot, 700, []fantasy.ToolCallContent{call("call_dup"), call("call_dup")})
		require.Len(t, results, 2)
		for _, tr := range results {
			text, ok := tr.Result.(fantasy.ToolResultOutputContentError)
			require.True(t, ok, "a call without a tool-call ID must fail: %v", tr.Result)
			require.ErrorContains(t, text.Error, "requires a deterministic tool-call ID")
		}
		require.Zero(t, sent(t, rf))
		require.Zero(t, charged(t, rf))
	})
}

// TestRecordNotifyUserCallConflict covers a run that loses the insert to a
// concurrent run of the same call. It must not own the send.
func TestRecordNotifyUserCallConflict(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	fdb := forkdbmock.NewMockStore(gomock.NewController(t))
	chatID, callID := uuid.New(), uuid.New()
	now := time.Date(2026, 5, 29, 23, 59, 0, 0, time.UTC)
	winner := forkdb.ChatUserNotification{
		ID:         uuid.New(),
		ChatID:     chatID,
		CreatedAt:  now,
		ToolCallID: uuid.NullUUID{UUID: callID, Valid: true},
	}
	gomock.InOrder(
		fdb.EXPECT().GetChatUserNotificationByToolCallID(gomock.Any(), callID).Return(forkdb.ChatUserNotification{}, sql.ErrNoRows),
		fdb.EXPECT().CountChatUserNotificationsSince(gomock.Any(), gomock.Any()).Return(int64(0), nil),
		fdb.EXPECT().InsertChatUserNotificationForToolCall(gomock.Any(), gomock.Any()).Return(int64(0), nil),
		fdb.EXPECT().GetChatUserNotificationByToolCallID(gomock.Any(), callID).Return(winner, nil),
	)
	row, owner, err := recordNotifyUserCall(ctx, fdb, chatID, callID, now)
	require.NoError(t, err)
	require.False(t, owner, "the loser of the insert must not send")
	require.Equal(t, winner, row)
}

type inboxNotification struct {
	ChatID  string
	Title   string
	Message string
}

// inboxNotifications returns the custom inbox notifications of userID.
func (f *workerTestFixture) inboxNotifications(t *testing.T, userID uuid.UUID) []inboxNotification {
	t.Helper()
	rows, err := f.sqlDB.QueryContext(testutil.Context(t, testutil.WaitShort), `
		SELECT payload FROM notification_messages
		WHERE user_id = $1 AND method = 'inbox' AND notification_template_id = $2`,
		userID, notifications.TemplateCustomNotification)
	require.NoError(t, err)
	defer rows.Close()
	var got []inboxNotification
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		var payload struct {
			Labels map[string]string `json:"labels"`
			Data   map[string]any    `json:"data"`
		}
		require.NoError(t, json.Unmarshal(raw, &payload))
		chatID, _ := payload.Data["chat_id"].(string)
		got = append(got, inboxNotification{ChatID: chatID, Title: payload.Labels["custom_title"], Message: payload.Labels["custom_message"]})
	}
	require.NoError(t, rows.Err())
	return got
}
