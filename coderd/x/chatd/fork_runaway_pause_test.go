package chatd_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/database/pubsub"
	coderdpubsub "github.com/coder/coder/v2/coderd/pubsub"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// runawayPauseMarker is in every call. The hint and the pause never show it.
const runawayPauseMarker = "marker-of-the-call"

// runawayPauseFixture has a chat whose model repeats one call. The chat gets a
// hint at 2 calls and pauses at 3.
type runawayPauseFixture struct {
	db      database.Store
	ps      pubsub.Pubsub
	push    *mockWebpushDispatcher
	sqlDB   *sql.DB
	fdb     forkdb.Store
	start   func(reg *prometheus.Registry) *chatd.Server
	create  chatd.CreateOptions
	prompts chan string // the text of each model request
}

// newRunawayPauseFixture calls onStep, if set, before the model answers.
func newRunawayPauseFixture(t *testing.T, onStep func(step int32)) runawayPauseFixture {
	db, ps, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	f := runawayPauseFixture{db: db, ps: ps, push: &mockWebpushDispatcher{}, sqlDB: sqlDB, prompts: make(chan string, 100)}
	var steps atomic.Int32
	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		var text strings.Builder
		for _, message := range req.Messages {
			_, _ = fmt.Fprintf(&text, "%s: %s\n", message.Role, message.Content)
		}
		f.prompts <- text.String()
		if onStep != nil {
			onStep(steps.Add(1))
		}
		if strings.Contains(text.String(), "stop now") {
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("Done.")...)
		}
		return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk("list_templates", `{"query":"`+runawayPauseMarker+`"}`))
	})
	user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
	var err error
	f.fdb, err = forkdb.From(db)
	require.NoError(t, err)
	number := func(n int32) sql.NullInt32 { return sql.NullInt32{Int32: n, Valid: true} }
	_, err = f.fdb.UpsertChatOrganizationRunawaySettings(testutil.Context(t, testutil.WaitLong), forkdb.UpsertChatOrganizationRunawaySettingsParams{
		OrganizationID: org.ID, Mode: sql.NullString{String: "pause", Valid: true}, SameResultHint: number(2), SameResultPause: number(3),
	})
	require.NoError(t, err)
	f.create = chatd.CreateOptions{
		OrganizationID: org.ID, OwnerID: user.ID, Title: "loop", ModelConfigID: model.ID,
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("Loop.")},
	}
	f.start = func(reg *prometheus.Registry) *chatd.Server {
		return newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
			cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
			cfg.Experiments = codersdk.Experiments{codersdk.ExperimentForkVersionedParts, codersdk.ExperimentForkRunawayGuard}
			cfg.PrometheusRegistry = reg
			cfg.WebpushDispatcher = f.push
		})
	}
	return f
}

func (f runawayPauseFixture) message(chatID uuid.UUID, text string) chatd.SendMessageOptions {
	return chatd.SendMessageOptions{
		ChatID: chatID, CreatedBy: f.create.OwnerID, BusyBehavior: chatd.SendMessageBusyBehaviorSteer,
		Content: []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)},
	}
}

// requirePaused waits for the pause after count calls, and requires one model
// request per call since the last check. It returns the last request.
func (f runawayPauseFixture) requirePaused(ctx context.Context, t *testing.T, chatID uuid.UUID, count, requests int) (request string) {
	t.Helper()
	chat := waitForChatStatus(ctx, t, f.db, chatID, database.ChatStatusError)
	var lastError codersdk.ChatError
	require.NoError(t, json.Unmarshal(chat.LastError.RawMessage, &lastError))
	require.Equal(t, codersdk.ChatError{
		Kind:    codersdk.ChatErrorKindSafetyPause,
		Message: fmt.Sprintf("Paused: the agent repeated the same tool call %d times with the same result. Send a message to say how to go on.", count),
	}, lastError)
	var rule, tool string
	var repeats, threshold int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, "SELECT rule, tool_name, repeats, threshold FROM chatd.chat_safety_pauses WHERE chat_id = $1 AND ended_at IS NULL", chatID).
		Scan(&rule, &tool, &repeats, &threshold))
	require.Equal(t, []any{"same_result", "list_templates", count, 3}, []any{rule, tool, repeats, threshold})
	require.Len(t, f.prompts, requests)
	for range requests {
		request = <-f.prompts
	}
	return request
}

func (f runawayPauseFixture) endReasons(ctx context.Context, t *testing.T, chatID uuid.UUID) (reasons string) {
	t.Helper()
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, "SELECT coalesce(string_agg(coalesce(end_reason, 'open'), ' ' ORDER BY paused_at), '') FROM chatd.chat_safety_pauses WHERE chat_id = $1", chatID).Scan(&reasons))
	return reasons
}

// TestForkRunawayPauseTurn pauses a loop, sends a waiting message of an agent
// now, and then continues with a message of the user on another server.
func TestForkRunawayPauseTurn(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newRunawayPauseFixture(t, nil)
	reg := prometheus.NewRegistry()
	server := f.start(reg)
	paused := make(chan string, 10)
	cancel, err := f.ps.Subscribe(coderdpubsub.ChatWatchEventChannel(f.create.OwnerID), func(_ context.Context, payload []byte) {
		var event codersdk.ChatWatchEvent
		if json.Unmarshal(payload, &event) == nil && event.Chat.Status == codersdk.ChatStatusError && event.Chat.LastError != nil {
			paused <- event.Chat.LastError.Message
		}
	})
	require.NoError(t, err)
	defer cancel()
	chat, err := server.CreateChat(ctx, f.create)
	require.NoError(t, err)

	const hint = "You repeated the same tool call 2 times with the same result."
	request := f.requirePaused(ctx, t, chat.ID, 3, 3)
	require.Contains(t, testutil.RequireReceive(ctx, t, paused), "call 3 times", "open clients hear of the pause")
	testutil.Eventually(ctx, t, func(context.Context) bool {
		return strings.Contains(f.push.getLastMessage().Body, "call 3 times")
	}, testutil.IntervalFast)
	require.Equal(t, 1, strings.Count(request, hint))
	var visibility, row string
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, "SELECT visibility, content FROM chat_messages WHERE chat_id = $1 AND content::text LIKE '%' || $2 || '%'", chat.ID, hint).Scan(&visibility, &row))
	require.Equal(t, "model", visibility)
	require.NotContains(t, row, runawayPauseMarker)

	// "Send now" ends the pause but keeps the count, so one more equal call
	// pauses again.
	sent, err := chatd.SendDelegated(ctx, server, f.message(chat.ID, "hurry"))
	require.NoError(t, err)
	require.True(t, sent.Queued)
	byUser := chatd.ForkWithSenderKey(ctx, database.APIKey{LoginType: database.LoginTypePassword})
	err = server.PromoteQueued(byUser, chatd.PromoteQueuedOptions{ChatID: chat.ID, QueuedMessageID: sent.QueuedMessage.ID})
	require.NoError(t, err)
	request = f.requirePaused(ctx, t, chat.ID, 4, 1)
	require.Contains(t, request, "hurry")
	require.Equal(t, 1, strings.Count(request, hint), "later steps still have the hint, and get no second one")
	require.Equal(t, "continued open", f.endReasons(ctx, t, chat.ID))
	require.NoError(t, server.Close())

	families, err := reg.Gather()
	require.NoError(t, err)
	counts := map[string]float64{}
	for _, family := range families {
		if family.GetName() == "coderd_chatd_runaway_total" {
			for _, metric := range family.GetMetric() {
				counts[metric.GetLabel()[0].GetValue()] = metric.GetCounter().GetValue()
			}
		}
	}
	require.Equal(t, map[string]float64{"hint": 1, "pause": 2}, counts)

	server = f.start(prometheus.NewRegistry())
	_, err = server.SendMessage(byUser, f.message(chat.ID, "Good, stop now."))
	require.NoError(t, err)
	waitForChatStatus(ctx, t, f.db, chat.ID, database.ChatStatusWaiting)
	require.Len(t, f.prompts, 1)
	require.Equal(t, "continued continued", f.endReasons(ctx, t, chat.ID))
}

// TestForkRunawayPauseSteerFirst sends a steer message during the step that
// reaches the pause. The chat gets it first. The pause follows a message of an
// agent, and not one of the user.
func TestForkRunawayPauseSteerFirst(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		send    func(context.Context, *chatd.Server, chatd.SendMessageOptions) (chatd.SendMessageResult, error)
		text    string
		pauses  bool
		reasons string
	}{
		"Agent": {chatd.SendDelegated, "hurry", true, "replaced open"},
		"User": {func(ctx context.Context, server *chatd.Server, opts chatd.SendMessageOptions) (chatd.SendMessageResult, error) {
			return server.SendMessage(ctx, opts)
		}, "Good, stop now.", false, "open"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			var f runawayPauseFixture
			var server *chatd.Server
			chats := make(chan uuid.UUID, 1)
			sent := make(chan error, 1)
			f = newRunawayPauseFixture(t, func(step int32) {
				if step == 3 {
					chatID := <-chats
					_, err := tc.send(ctx, server, f.message(chatID, tc.text))
					sent <- err
				}
			})
			server = f.start(prometheus.NewRegistry())
			chat, err := server.CreateChat(ctx, f.create)
			require.NoError(t, err)
			// The row of a pause that ended while the experiment was off.
			require.NoError(t, f.fdb.InsertChatSafetyPause(ctx, forkdb.InsertChatSafetyPauseParams{ChatID: chat.ID, Rule: "same_result", ToolName: "bash", Repeats: 9, Threshold: 9}))
			chats <- chat.ID
			require.NoError(t, testutil.RequireReceive(ctx, t, sent))

			if tc.pauses {
				f.requirePaused(ctx, t, chat.ID, 3, 3)
			} else {
				waitForChatStatus(ctx, t, f.db, chat.ID, database.ChatStatusWaiting)
				require.Len(t, f.prompts, 4)
			}
			queued, err := f.db.GetChatQueuedMessages(ctx, chat.ID)
			require.NoError(t, err)
			require.Empty(t, queued)
			require.True(t, slices.ContainsFunc(chatMessages(ctx, t, f.db, chat.ID), func(row database.ChatMessage) bool {
				return row.Role == database.ChatMessageRoleUser && strings.Contains(string(row.Content.RawMessage), tc.text)
			}))
			require.Equal(t, tc.reasons, f.endReasons(ctx, t, chat.ID))
		})
	}
}
