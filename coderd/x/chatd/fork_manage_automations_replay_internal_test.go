package chatd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/audit"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatautomation"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

// lossyTransport loses the answer to each events/subscribe request while lose
// is set: the server gets the request and answers, and the client sees a
// failed exchange.
type lossyTransport struct {
	lose atomic.Bool
}

func (l *lossyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !l.lose.Load() || req.Body == nil {
		return http.DefaultTransport.RoundTrip(req)
	}
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	req = req.Clone(req.Context())
	req.Body = io.NopCloser(bytes.NewReader(body))
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil || !bytes.Contains(body, []byte(`"events/subscribe"`)) {
		return resp, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return nil, xerrors.New("connection reset after the request was sent")
}

// replayFaultStore fails to store a webhook grant while failGrant is set, so
// a subscribe that the server accepted is not recorded, and runs the lookup
// hook of a context around each tool call lookup.
type replayFaultStore struct {
	database.Store
	failGrant *atomic.Bool
}

func (s replayFaultStore) UpdateChatAutomationWebhookGrant(ctx context.Context, arg database.UpdateChatAutomationWebhookGrantParams) (int64, error) {
	if s.failGrant.Load() {
		return 0, xerrors.New("store unavailable")
	}
	return s.Store.UpdateChatAutomationWebhookGrant(ctx, arg)
}

func (s replayFaultStore) ForkUnwrap() database.Store           { return s.Store }
func (replayFaultStore) ForkWrap(fdb forkdb.Store) forkdb.Store { return lookupHookStore{Store: fdb} }

// lookupHookKey marks a context with a hook that gets each tool call lookup
// of the run and decides when it happens.
type lookupHookKey struct{}

type lookupHookStore struct {
	forkdb.Store
}

func (s lookupHookStore) GetChatAutomationToolCall(ctx context.Context, arg forkdb.GetChatAutomationToolCallParams) (forkdb.ChatAutomationToolCall, error) {
	hook, ok := ctx.Value(lookupHookKey{}).(func(lookup func()))
	if !ok {
		return s.Store.GetChatAutomationToolCall(ctx, arg)
	}
	var (
		call forkdb.ChatAutomationToolCall
		err  error
	)
	hook(func() { call, err = s.Store.GetChatAutomationToolCall(ctx, arg) })
	return call, err
}

func TestForkManageAutomationsReplay(t *testing.T) {
	t.Parallel()

	type fixture struct {
		db      database.Store
		server  *Server
		chat    database.Chat
		org     database.Organization
		user    database.User
		events  *fakeEventsServer
		auditor *audit.MockAuditor
		lossy   *lossyTransport
		// failGrant makes the server fail to store webhook grants.
		failGrant *atomic.Bool
	}
	setupWith := func(t *testing.T, accessURL string, delivery []mcpclient.DeliveryMode, experiments codersdk.Experiments) fixture {
		db, ps := dbtestutil.NewDB(t)
		user, org, model := seedInternalChatDeps(t, db)
		events, serverURL := newFakeEventsServer(t)
		events.delivery = delivery
		cfg := dbgen.MCPServerConfig(t, db, database.MCPServerConfig{OrganizationID: org.ID, Slug: "events", Url: serverURL + "?token=secret", CreatedBy: uuid.NullUUID{UUID: user.ID, Valid: true}})
		chat := dbgen.Chat(t, db, database.Chat{OrganizationID: org.ID, OwnerID: user.ID, LastModelConfigID: model.ID, MCPServerIDs: []uuid.UUID{cfg.ID}})
		parsed, err := url.Parse(accessURL)
		require.NoError(t, err)
		auditor := audit.NewMock()
		lossy := &lossyTransport{}
		failGrant := &atomic.Bool{}
		server, err := New(newRecordingPubsub(ps), Config{
			Logger:             slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
			Database:           replayFaultStore{Store: db, failGrant: failGrant},
			ReplicaID:          uuid.New(),
			Experiments:        experiments,
			AutomationsEnabled: func(context.Context, uuid.UUID) bool { return true },
			AccessURL:          parsed,
			Auditor:            mockAuditorPtr(auditor),
			// The fake server listens on loopback, which the default client refuses.
			MCPHTTPClient: &http.Client{Transport: lossy},
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		f := fixture{db: db, server: server, chat: chat, org: org, user: user, events: events, auditor: auditor, lossy: lossy, failGrant: failGrant}
		events.receive = func(callbackURL string, header http.Header, body []byte) (int, string) {
			id, err := uuid.Parse(path.Base(path.Dir(callbackURL)))
			if err != nil {
				return http.StatusNotFound, ""
			}
			return server.ReceiveMCPEventWebhook(context.Background(), id, header, body)
		}
		return f
	}
	on := codersdk.Experiments{codersdk.ExperimentForkToolOrdering}
	setup := func(t *testing.T) fixture {
		return setupWith(t, "", []mcpclient.DeliveryMode{mcpclient.DeliveryPoll}, on)
	}
	// tool is manage_automations as appendForkTools hands it to the chat loop.
	tool := func(f fixture) fantasy.AgentTool {
		return f.server.withForkAutomationReplay([]fantasy.AgentTool{f.server.manageAutomationsTool(f.chat)})[0]
	}
	// run calls the tool as the chat loop does: the tool call ID is in the
	// context, and a replay of the call runs it again with the same ID.
	run := func(ctx context.Context, t *testing.T, f fixture, callID uuid.UUID, input string) fantasy.ToolResponse {
		t.Helper()
		tool := tool(f)
		resp, err := tool.Run(workspacesdk.WithToolCallID(ctx, callID), fantasy.ToolCall{ID: callID.String(), Name: chatautomation.ToolName, Input: input})
		require.NoError(t, err)
		return resp
	}
	createdID := func(t *testing.T, resp fantasy.ToolResponse) uuid.UUID {
		t.Helper()
		require.False(t, resp.IsError, resp.Content)
		var created struct {
			ID uuid.UUID `json:"id"`
		}
		require.NoError(t, json.Unmarshal([]byte(resp.Content), &created))
		require.NotEqual(t, uuid.Nil, created.ID)
		return created.ID
	}
	automationsOf := func(ctx context.Context, t *testing.T, f fixture) []database.ChatAutomation {
		t.Helper()
		rows, err := f.db.GetChatAutomationsByOrganizationID(ctx, database.GetChatAutomationsByOrganizationIDParams{OrganizationID: f.org.ID, OwnerID: f.user.ID})
		require.NoError(t, err)
		var ofChat []database.ChatAutomation
		for _, row := range rows {
			if row.TargetChatID == (uuid.NullUUID{UUID: f.chat.ID, Valid: true}) {
				ofChat = append(ofChat, row)
			}
		}
		return ofChat
	}
	audits := func(f fixture, action database.AuditAction) int {
		n := 0
		for _, l := range f.auditor.AuditLogs() {
			if l.ResourceType == database.ResourceTypeChatAutomation && l.Action == action {
				n++
			}
		}
		return n
	}
	const createInput = `{"action":"create","name":"done check","prompt":"Check /tmp/done.","schedule_cron":"*/5 * * * *","schedule_time_zone":"UTC"}`
	const subscribeInput = `{"action":"subscribe","name":"pushes","prompt":"Review the push.","mcp_server":"events","event":"repo.push","arguments":{"repo":"coder/coder"}}`

	t.Run("CreateReplayReturnsFirstAutomation", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setup(t)
		callID := uuid.New()
		first := createdID(t, run(ctx, t, f, callID, createInput))
		replayed := run(ctx, t, f, callID, createInput)
		require.Equal(t, first, createdID(t, replayed))
		require.Len(t, automationsOf(ctx, t, f), 1)
		require.Equal(t, 1, audits(f, database.AuditActionCreate))
	})

	t.Run("DistinctCallsWithSameArgumentsBothCreate", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setup(t)
		a := createdID(t, run(ctx, t, f, uuid.New(), createInput))
		b := createdID(t, run(ctx, t, f, uuid.New(), createInput))
		require.NotEqual(t, a, b)
		require.Len(t, automationsOf(ctx, t, f), 2)
	})

	t.Run("ReplayAfterDeleteDoesNotRecreate", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setup(t)
		callID := uuid.New()
		id := createdID(t, run(ctx, t, f, callID, createInput))
		require.False(t, run(ctx, t, f, uuid.New(), fmt.Sprintf(`{"action":"delete","automation_id":%q}`, id)).IsError)
		require.Empty(t, automationsOf(ctx, t, f))

		replayed := run(ctx, t, f, callID, createInput)
		require.True(t, replayed.IsError, replayed.Content)
		require.Contains(t, replayed.Content, id.String())
		require.Contains(t, replayed.Content, "was deleted")
		require.Empty(t, automationsOf(ctx, t, f))
		require.Equal(t, 1, audits(f, database.AuditActionCreate))
	})

	t.Run("ReplayAtLimitReturnsFirstAutomation", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setup(t)
		callID := uuid.New()
		first := createdID(t, run(ctx, t, f, callID, createInput))
		for range chatautomation.MaxAutomationsPerOwner - 1 {
			dbgen.ChatAutomation(t, f.db, database.ChatAutomation{OrganizationID: f.org.ID, OwnerID: f.user.ID})
		}
		require.True(t, run(ctx, t, f, uuid.New(), createInput).IsError)
		require.Equal(t, first, createdID(t, run(ctx, t, f, callID, createInput)))
	})

	t.Run("ConcurrentReplaysCreateOnce", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setup(t)
		callID := uuid.New()
		const runs = 4
		ids := make([]uuid.UUID, runs)
		var wg sync.WaitGroup
		for i := range runs {
			wg.Go(func() {
				resp, err := tool(f).Run(workspacesdk.WithToolCallID(ctx, callID), fantasy.ToolCall{ID: callID.String(), Name: chatautomation.ToolName, Input: createInput})
				if err == nil && !resp.IsError {
					var created struct {
						ID uuid.UUID `json:"id"`
					}
					_ = json.Unmarshal([]byte(resp.Content), &created)
					ids[i] = created.ID
				}
			})
		}
		wg.Wait()
		rows := automationsOf(ctx, t, f)
		require.Len(t, rows, 1)
		for _, id := range ids {
			require.Equal(t, rows[0].ID, id)
		}
		require.Equal(t, 1, audits(f, database.AuditActionCreate))
	})

	t.Run("SubscribeReplayReturnsFirstSubscription", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setup(t)
		callID := uuid.New()
		first := createdID(t, run(ctx, t, f, callID, subscribeInput))
		f.events.mu.Lock()
		polls := f.events.polls
		f.events.mu.Unlock()
		replayed := run(ctx, t, f, callID, subscribeInput)
		require.Equal(t, first, createdID(t, replayed))
		require.Contains(t, replayed.Content, `"state":"active"`)
		require.Len(t, automationsOf(ctx, t, f), 1)
		f.events.mu.Lock()
		require.Equal(t, polls, f.events.polls, "the replay polled the MCP server again")
		f.events.mu.Unlock()
	})

	t.Run("WebhookSubscribeReplaySubscribesOnce", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setupWith(t, "https://coder.example.com", []mcpclient.DeliveryMode{mcpclient.DeliveryWebhook, mcpclient.DeliveryPoll}, on)
		callID := uuid.New()
		first := createdID(t, run(ctx, t, f, callID, subscribeInput))
		require.Equal(t, first, createdID(t, run(ctx, t, f, callID, subscribeInput)))
		require.Len(t, automationsOf(ctx, t, f), 1)
		f.events.mu.Lock()
		require.Len(t, f.events.subscribes, 1)
		f.events.mu.Unlock()
	})

	t.Run("WebhookFallbackReplayReturnsPollAutomation", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setupWith(t, "https://coder.example.com", []mcpclient.DeliveryMode{mcpclient.DeliveryWebhook, mcpclient.DeliveryPoll}, on)
		// CallbackEndpointError: the server cannot reach the webhook URL,
		// so the call discards the webhook automation and polls instead.
		f.events.subscribeCode = -32027
		callID := uuid.New()
		first := run(ctx, t, f, callID, subscribeInput)
		require.Contains(t, first.Content, `"delivery":"poll"`)
		id := createdID(t, first)
		require.Equal(t, id, createdID(t, run(ctx, t, f, callID, subscribeInput)))
		require.Len(t, automationsOf(ctx, t, f), 1)
		f.events.mu.Lock()
		require.Len(t, f.events.subscribes, 1)
		f.events.mu.Unlock()
	})

	t.Run("FailedWebhookSubscribeReplaySubscribesAgain", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setupWith(t, "https://coder.example.com", []mcpclient.DeliveryMode{mcpclient.DeliveryWebhook}, on)
		f.events.subscribeCode = -32024
		callID := uuid.New()
		require.True(t, run(ctx, t, f, callID, subscribeInput).IsError)
		require.Empty(t, automationsOf(ctx, t, f))
		f.events.mu.Lock()
		f.events.subscribeCode = 0
		f.events.mu.Unlock()
		createdID(t, run(ctx, t, f, callID, subscribeInput))
		require.Len(t, automationsOf(ctx, t, f), 1)
		f.events.mu.Lock()
		require.Len(t, f.events.subscribes, 2)
		f.events.mu.Unlock()
	})

	subscribes := func(f fixture) int {
		f.events.mu.Lock()
		defer f.events.mu.Unlock()
		return len(f.events.subscribes)
	}
	webhookOnly := []mcpclient.DeliveryMode{mcpclient.DeliveryWebhook}

	t.Run("LostSubscribeAnswerIsNotRetried", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setupWith(t, "https://coder.example.com", webhookOnly, on)
		// The server subscribes and answers, and the answer is lost, so
		// whether a subscription exists is unknown.
		f.lossy.lose.Store(true)
		callID := uuid.New()
		first := run(ctx, t, f, callID, subscribeInput)
		require.True(t, first.IsError, first.Content)
		require.Contains(t, first.Content, "whether the server subscribed is unknown")
		require.NotContains(t, first.Content, "refused the subscription")
		require.Equal(t, 1, subscribes(f))
		require.Empty(t, automationsOf(ctx, t, f))

		f.lossy.lose.Store(false)
		replayed := run(ctx, t, f, callID, subscribeInput)
		require.True(t, replayed.IsError, replayed.Content)
		require.Contains(t, replayed.Content, "whether the server subscribed is unknown")
		require.Equal(t, 1, subscribes(f), "the replay subscribed again")
		require.Empty(t, automationsOf(ctx, t, f))

		createdID(t, run(ctx, t, f, uuid.New(), subscribeInput))
		require.Equal(t, 2, subscribes(f))
		require.Equal(t, 1, audits(f, database.AuditActionCreate))
	})

	t.Run("CanceledSubscribeLeavesPending", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setupWith(t, "https://coder.example.com", webhookOnly, on)
		// The run stops after the server got the subscribe and before
		// Coder read its answer, so the subscription stays pending.
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		f.events.mu.Lock()
		receive := f.events.receive
		f.events.receive = func(callbackURL string, header http.Header, body []byte) (int, string) {
			status, challenge := receive(callbackURL, header, body)
			cancel()
			return status, challenge
		}
		f.events.mu.Unlock()
		callID := uuid.New()
		_, _ = tool(f).Run(workspacesdk.WithToolCallID(runCtx, callID), fantasy.ToolCall{ID: callID.String(), Name: chatautomation.ToolName, Input: subscribeInput})
		rows := automationsOf(ctx, t, f)
		require.Len(t, rows, 1)
		f.events.mu.Lock()
		f.events.receive = receive
		f.events.mu.Unlock()

		replayed := run(ctx, t, f, callID, subscribeInput)
		require.True(t, replayed.IsError, replayed.Content)
		require.Contains(t, replayed.Content, rows[0].ID.String())
		require.Contains(t, replayed.Content, "still pending")
		require.Equal(t, 1, subscribes(f), "the replay subscribed again")
		require.Len(t, automationsOf(ctx, t, f), 1)

		// The renewer refreshes the stranded subscription at the same
		// webhook URL after its pending lease, and a replay then returns it.
		f.server.tickWebhookRenewals(ctx, time.Now().Add(3*time.Minute))
		f.events.mu.Lock()
		require.Len(t, f.events.subscribes, 2)
		require.Equal(t, f.events.subscribes[0].Delivery.URL, f.events.subscribes[1].Delivery.URL)
		require.Equal(t, f.events.subscribes[0].Delivery.Secret, f.events.subscribes[1].Delivery.Secret)
		f.events.mu.Unlock()
		subs, err := f.db.GetChatAutomationMCPSubscriptionsByAutomationIDs(ctx, []uuid.UUID{rows[0].ID})
		require.NoError(t, err)
		require.Equal(t, database.ChatAutomationSubscriptionStateActive, subs[0].State)

		replayed = run(ctx, t, f, callID, subscribeInput)
		require.Equal(t, rows[0].ID, createdID(t, replayed))
		require.Contains(t, replayed.Content, `"state":"active"`)
		require.Equal(t, 2, subscribes(f), "the replay subscribed again")
		require.Len(t, automationsOf(ctx, t, f), 1)
		// The canceled run stopped before its create audit, and the
		// replay adds none.
		require.Equal(t, 0, audits(f, database.AuditActionCreate))
	})

	t.Run("GrantStoreFailureIsNotRetried", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setupWith(t, "https://coder.example.com", webhookOnly, on)
		// The server subscribes and answers, and Coder fails to store the
		// grant, so the server holds a subscription that Coder discarded.
		f.failGrant.Store(true)
		callID := uuid.New()
		first := run(ctx, t, f, callID, subscribeInput)
		require.True(t, first.IsError, first.Content)
		require.Contains(t, first.Content, "whether the server subscribed is unknown")
		require.NotContains(t, first.Content, "refused the subscription")
		require.Equal(t, 1, subscribes(f))
		require.Empty(t, automationsOf(ctx, t, f))

		f.failGrant.Store(false)
		replayed := run(ctx, t, f, callID, subscribeInput)
		require.True(t, replayed.IsError, replayed.Content)
		require.Contains(t, replayed.Content, "whether the server subscribed is unknown")
		require.Equal(t, 1, subscribes(f), "the replay subscribed again")
		require.Empty(t, automationsOf(ctx, t, f))
		require.Equal(t, 0, audits(f, database.AuditActionCreate))

		createdID(t, run(ctx, t, f, uuid.New(), subscribeInput))
		require.Equal(t, 2, subscribes(f))
		require.Equal(t, 1, audits(f, database.AuditActionCreate))
	})

	t.Run("ConcurrentRunDuringPendingSetup", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setupWith(t, "https://coder.example.com", webhookOnly, on)
		callID := uuid.New()
		// A second run of the call starts while the first one waits for
		// the server, whose verification shows the pending subscription.
		var (
			once       sync.Once
			concurrent fantasy.ToolResponse
			runErr     error
		)
		f.events.mu.Lock()
		receive := f.events.receive
		f.events.receive = func(callbackURL string, header http.Header, body []byte) (int, string) {
			once.Do(func() {
				concurrent, runErr = tool(f).Run(workspacesdk.WithToolCallID(ctx, callID), fantasy.ToolCall{ID: callID.String(), Name: chatautomation.ToolName, Input: subscribeInput})
			})
			return receive(callbackURL, header, body)
		}
		f.events.mu.Unlock()
		first := createdID(t, run(ctx, t, f, callID, subscribeInput))
		require.NoError(t, runErr)
		require.True(t, concurrent.IsError, concurrent.Content)
		require.Contains(t, concurrent.Content, first.String())
		require.Contains(t, concurrent.Content, "still pending")

		replayed := run(ctx, t, f, callID, subscribeInput)
		require.Equal(t, first, createdID(t, replayed))
		require.Contains(t, replayed.Content, `"state":"active"`)
		require.Equal(t, 1, subscribes(f))
		require.Len(t, automationsOf(ctx, t, f), 1)
		require.Equal(t, 1, audits(f, database.AuditActionCreate))
	})

	t.Run("ConcurrentRunAfterDroppedRecord", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setupWith(t, "https://coder.example.com", webhookOnly, on)
		callID := uuid.New()
		// Run b misses the record, then loses the claim to run a, whose
		// subscribe the server refuses, so a drops the record before b
		// looks it up again.
		var (
			bMissed     = make(chan struct{})
			aClaimed    = make(chan struct{})
			bConflicted = make(chan struct{})
			aDone       = make(chan struct{})
			lookups     int
		)
		wait := func(c chan struct{}) {
			select {
			case <-c:
			case <-ctx.Done():
			}
		}
		hook := func(lookup func()) {
			lookups++
			switch lookups {
			case 1:
				lookup()
				close(bMissed)
				wait(aClaimed)
			case 2:
				close(bConflicted)
				wait(aDone)
				lookup()
			default:
				lookup()
			}
		}
		f.events.mu.Lock()
		f.events.receive = func(string, http.Header, []byte) (int, string) {
			close(aClaimed)
			wait(bConflicted)
			// A failed verification is a definitive refusal.
			return http.StatusNotFound, ""
		}
		f.events.mu.Unlock()
		type result struct {
			resp fantasy.ToolResponse
			err  error
		}
		bResult := make(chan result, 1)
		go func() {
			bCtx := context.WithValue(workspacesdk.WithToolCallID(ctx, callID), lookupHookKey{}, hook)
			resp, err := tool(f).Run(bCtx, fantasy.ToolCall{ID: callID.String(), Name: chatautomation.ToolName, Input: subscribeInput})
			bResult <- result{resp, err}
		}()
		wait(bMissed)
		a := run(ctx, t, f, callID, subscribeInput)
		close(aDone)
		require.True(t, a.IsError, a.Content)

		var b result
		select {
		case b = <-bResult:
		case <-ctx.Done():
			t.Fatal("run b did not return")
		}
		require.NoError(t, b.err)
		require.True(t, b.resp.IsError, b.resp.Content)
		require.Contains(t, b.resp.Content, "Another run of this call created an automation and then dropped it")
		require.Equal(t, 1, subscribes(f), "run b subscribed in place of run a")
		require.Empty(t, automationsOf(ctx, t, f))
		require.Equal(t, 0, audits(f, database.AuditActionCreate))
	})

	t.Run("ExperimentOffRunsAgain", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := setupWith(t, "", []mcpclient.DeliveryMode{mcpclient.DeliveryPoll}, nil)
		callID := uuid.New()
		createdID(t, run(ctx, t, f, callID, createInput))
		createdID(t, run(ctx, t, f, callID, createInput))
		require.Len(t, automationsOf(ctx, t, f), 2)
	})
}
