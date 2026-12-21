package chatd

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

const forkCLIJournalLease = time.Minute

type forkCLIJournalFixture struct {
	db      database.Store
	clock   *quartz.Mock
	journal *forkclijournal.Journal
	chat    database.Chat
	msg     database.ChatMessage
	// agentID and workspaceID name the workspace the bash call runs in.
	agentID     uuid.UUID
	workspaceID uuid.UUID
}

func newForkCLIJournalFixture(t *testing.T) forkCLIJournalFixture {
	t.Helper()
	db, _ := dbtestutil.NewDB(t)
	clock := quartz.NewMock(t)
	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    dbgen.Organization(t, db, database.Organization{}).ID,
		OwnerID:           dbgen.User(t, db, database.User{}).ID,
		LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{}).ID,
	})
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	return forkCLIJournalFixture{
		db:          db,
		clock:       clock,
		journal:     forkclijournal.New(db, clock, forkCLIJournalLease),
		chat:        chat,
		msg:         msg,
		agentID:     uuid.New(),
		workspaceID: uuid.New(),
	}
}

// scope returns the journal scope of one bash call, held by a new worker.
func (f forkCLIJournalFixture) scope(t *testing.T) *forkCLIJournalScope {
	return &forkCLIJournalScope{
		Store: f.db,
		Lease: forkCLIJournalLease,
		Key: forkclitool.JournalKey{
			OrganizationID:     f.chat.OrganizationID,
			ChatID:             f.chat.ID,
			AssistantMessageID: f.msg.ID,
			ProviderCallID:     "call_bash",
		},
		ActorID:   f.chat.OwnerID,
		AgentID:   f.agentID,
		ProcessID: "proc-1",
		Owner:     uuid.New(),
		Clock:     f.clock,
		Logger:    slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
	}
}

// grant points d at the bash call of scope and returns the grant the server
// issues for it.
func (f forkCLIJournalFixture) grant(t *testing.T, d *forkCLIDispatcher, scope *forkCLIJournalScope) forkclitool.Grant {
	t.Helper()
	d.Scope = forkCLIGrantScope{
		ActorID:        scope.ActorID,
		OrganizationID: scope.Key.OrganizationID,
		ChatID:         scope.Key.ChatID,
		AgentID:        scope.AgentID,
		WorkspaceID:    f.workspaceID,
		ProcessID:      scope.ProcessID,
		ParentCallID:   scope.Key.ProviderCallID,
	}
	return forkCLITestGrant(t, d)
}

func (f forkCLIJournalFixture) coordinator(t *testing.T, d *forkCLIDispatcher, scope *forkCLIJournalScope) *forkCLICoordinator {
	t.Helper()
	c, err := newForkCLIJournaledCoordinator(testutil.Context(t, testutil.WaitLong), d, f.grant(t, d, scope), 4, scope)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

// bound returns the scope of one bash call ready to journal.
func (f forkCLIJournalFixture) bound(t *testing.T) *forkCLIJournalScope {
	t.Helper()
	scope, err := f.scope(t).bind()
	require.NoError(t, err)
	return scope
}

func TestForkCLIJournalConstructor(t *testing.T) {
	t.Parallel()
	f := newForkCLIJournalFixture(t)
	d := newForkCLITestDispatcher(t, nil, newForkCLITestTool("todo_read"))

	for name, scope := range map[string]func() *forkCLIJournalScope{
		"NoScope": func() *forkCLIJournalScope { return nil },
		"NoStore": func() *forkCLIJournalScope {
			s := f.scope(t)
			s.Store = nil
			return s
		},
		"NoOwner": func() *forkCLIJournalScope {
			s := f.scope(t)
			s.Owner = uuid.Nil
			return s
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, err := newForkCLIJournaledCoordinator(testutil.Context(t, testutil.WaitLong), d, forkCLITestGrant(t, d), 4, scope())
			require.Error(t, err)
			require.Nil(t, c, "a scope that cannot journal never yields a coordinator")
		})
	}
}

// row returns the journal row of a request ID, or false when there is none.
func (f forkCLIJournalFixture) row(ctx context.Context, t *testing.T, requestID uuid.UUID) (forkdb.ChatNestedCall, bool) {
	t.Helper()
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	rows, err := fdb.ListChatNestedCalls(ctx, forkdb.ListChatNestedCallsParams{ChatID: f.chat.ID, LimitCount: 100})
	require.NoError(t, err)
	for _, row := range rows {
		if row.RequestID == requestID {
			return row, true
		}
	}
	return forkdb.ChatNestedCall{}, false
}

func TestForkCLIJournalReplay(t *testing.T) {
	t.Parallel()
	const secret = "ui-only-secret-value"
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	hooks, consumer := newForkCLIHookTrigger(t, nil)
	tool := newForkCLITestTool("todo_read")
	tool.run = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		resp := fantasy.NewTextResponse("ran todo_read")
		resp.Metadata = `{"ui_only":"` + secret + `"}`
		return resp, nil
	}
	d := newForkCLITestDispatcher(t, hooks, tool)
	c := f.coordinator(t, d, f.scope(t))
	inv := forkCLITestCall("todo_read", `{"n":1}`)

	first := c.Call(ctx, inv)
	require.NoError(t, first.Err)
	require.Equal(t, forkclitool.CallCompleted, first.Result.Status)
	require.Equal(t, []forkclitool.Content{{Type: "text", Text: "ran todo_read"}}, first.Result.Content)
	require.NotNil(t, first.Billed)

	retry := c.Call(ctx, inv)
	require.NoError(t, retry.Err)
	require.Equal(t, first.Result, retry.Result, "a retry replays the recorded outcome")
	require.Nil(t, retry.Billed, "a replay is not billed")
	require.Empty(t, retry.HookResults)

	stored, ok := f.row(ctx, t, inv.RequestID)
	require.True(t, ok)

	// Another worker that serves a retry of the same bash call replays too.
	other := f.coordinator(t, d, f.scope(t))
	again := other.Call(ctx, inv)
	require.NoError(t, again.Err)
	require.Equal(t, first.Result, again.Result)
	require.Nil(t, again.Billed)
	require.Empty(t, again.HookResults)

	require.Len(t, tool.calls(), 1, "the tool ran once")
	require.Len(t, consumer.recorded(), 2, "pre and post tool use hooks ran once")
	require.Len(t, c.Close().Billed, 1, "the call is billed once")

	row, ok := f.row(ctx, t, inv.RequestID)
	require.True(t, ok)
	require.Equal(t, string(forkclitool.EventCompleted), row.State)
	require.Equal(t, inv.ToolID, row.ToolID)
	require.Equal(t, stored.LastSeq, row.LastSeq, "a replay records no event")
	require.Equal(t, stored.ResultDigest, row.ResultDigest)
	require.Len(t, other.Close().Billed, 0, "a replay bills nothing")
	require.NotContains(t, string(row.Result.RawMessage), secret)
	require.NotContains(t, string(row.Result.RawMessage), "ui_only")
}

func TestForkCLIJournalPolicyRecheck(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	tool := newForkCLITestTool("todo_read")
	d := newForkCLITestDispatcher(t, nil, tool)
	c := f.coordinator(t, d, f.scope(t))
	inv := forkCLITestCall("todo_read", `{}`)

	first := c.Call(ctx, inv)
	require.Equal(t, forkclitool.CallCompleted, first.Result.Status)
	stored, ok := f.row(ctx, t, inv.RequestID)
	require.True(t, ok)

	// The policy changes after the call ran. The grant the call ran under
	// no longer holds, and a grant issued after the change gets a fresh
	// refusal. Neither discloses the stored result.
	d.Classify = func(forkCLIToolIdentity) forkCLIAuthority { return forkCLIAuthorityUnknown }
	requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallError, forkclitool.ErrorGrantExpired)
	refused := f.coordinator(t, d, f.scope(t)).Call(ctx, inv)
	requireForkCLIError(t, refused, forkclitool.CallDenied, forkclitool.ErrorUnavailable)

	d.Classify = func(forkCLIToolIdentity) forkCLIAuthority { return forkCLIAuthorityScript }
	d.Env.Tools = nil
	requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallError, forkclitool.ErrorGrantExpired)
	removed := f.coordinator(t, d, f.scope(t)).Call(ctx, inv)
	requireForkCLIError(t, removed, forkclitool.CallError, forkclitool.ErrorUnknownTool)

	row, ok := f.row(ctx, t, inv.RequestID)
	require.True(t, ok)
	require.Equal(t, stored.State, row.State, "a refusal does not change the recorded call")
	require.Equal(t, stored.ResultDigest, row.ResultDigest)
	require.Equal(t, stored.LastSeq, row.LastSeq)

	d.Env.Tools = []fantasy.AgentTool{tool}
	require.Equal(t, first.Result, c.Call(ctx, inv).Result, "the allowed retry replays")
	require.Len(t, tool.calls(), 1)
}

func TestForkCLIJournalDenials(t *testing.T) {
	t.Parallel()

	t.Run("Policy", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		hooks, consumer := newForkCLIHookTrigger(t, nil)
		tool := newForkCLITestTool("todo_read")
		d := newForkCLITestDispatcher(t, hooks, tool)
		d.Classify = nil
		c := f.coordinator(t, d, f.scope(t))
		inv := forkCLITestCall("todo_read", `{}`)

		first := c.Call(ctx, inv)
		requireForkCLIError(t, first, forkclitool.CallDenied, forkclitool.ErrorUnavailable)
		row, ok := f.row(ctx, t, inv.RequestID)
		require.True(t, ok, "the refusal is recorded")
		require.Equal(t, string(forkclitool.EventDenied), row.State)

		// A request ID that was refused stays refused when the policy later
		// allows the tool, so a retry cannot turn a refusal into a run. The
		// retry replays the refusal exactly and has no new effects.
		d.Classify = func(forkCLIToolIdentity) forkCLIAuthority { return forkCLIAuthorityScript }
		requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallError, forkclitool.ErrorGrantExpired)
		allowed := f.coordinator(t, d, f.scope(t))
		replay := allowed.Call(ctx, inv)
		require.NoError(t, replay.Err)
		require.Equal(t, first.Result, replay.Result)
		require.Nil(t, replay.Billed)
		require.Empty(t, replay.HookResults)
		after, ok := f.row(ctx, t, inv.RequestID)
		require.True(t, ok)
		require.Equal(t, row.State, after.State)
		require.Equal(t, row.LastSeq, after.LastSeq, "a replay records no event")
		require.Equal(t, row.ResultDigest, after.ResultDigest)

		// A later revocation is refused afresh, not with the stored refusal.
		d.Env.Tools = nil
		requireForkCLIError(t, allowed.Call(ctx, inv), forkclitool.CallError, forkclitool.ErrorGrantExpired)
		requireForkCLIError(t, f.coordinator(t, d, f.scope(t)).Call(ctx, inv), forkclitool.CallError, forkclitool.ErrorUnknownTool)

		require.Empty(t, tool.calls())
		require.Empty(t, consumer.recorded(), "no hook runs for a refused call")
		require.Empty(t, c.Close().Billed)
		require.Empty(t, allowed.Close().Billed)
	})

	t.Run("Hook", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		hooks, consumer := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, `{"permission":{"decision":"deny","reason":"not here"}}`
		})
		tool := newForkCLITestTool("todo_read")
		c := f.coordinator(t, newForkCLITestDispatcher(t, hooks, tool), f.scope(t))
		inv := forkCLITestCall("todo_read", `{}`)

		denied := c.Call(ctx, inv)
		requireForkCLIError(t, denied, forkclitool.CallDenied, forkclitool.ErrorDenied)
		require.Equal(t, denied.Result, c.Call(ctx, inv).Result)
		require.Len(t, consumer.recorded(), 1, "the hook is not asked again on a retry")
		require.Empty(t, tool.calls())
		row, ok := f.row(ctx, t, inv.RequestID)
		require.True(t, ok)
		require.Equal(t, string(forkclitool.EventDenied), row.State)
	})
}

// stored returns every journal row and event of the chat as JSON.
func (f forkCLIJournalFixture) stored(ctx context.Context, t *testing.T) string {
	t.Helper()
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	rows, err := fdb.ListChatNestedCalls(ctx, forkdb.ListChatNestedCallsParams{ChatID: f.chat.ID, LimitCount: 100})
	require.NoError(t, err)
	events, err := fdb.ListChatNestedCallEvents(ctx, forkdb.ListChatNestedCallEventsParams{ChatID: f.chat.ID, LimitCount: 100})
	require.NoError(t, err)
	out, err := json.Marshal(map[string]any{"rows": rows, "events": events})
	require.NoError(t, err)
	return string(out)
}

func (f forkCLIJournalFixture) purge(ctx context.Context, t *testing.T, requestID uuid.UUID) {
	t.Helper()
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	_, err = fdb.PurgeChatNestedCallPayloads(ctx, forkdb.PurgeChatNestedCallPayloadsParams{Before: f.clock.Now().Add(time.Hour), LimitCount: 100})
	require.NoError(t, err)
	row, ok := f.row(ctx, t, requestID)
	require.True(t, ok)
	require.True(t, row.PayloadPurgedAt.Valid)
}

func TestForkCLIJournalTurnFailure(t *testing.T) {
	t.Parallel()
	const secret = "hook-and-tool-secret"

	for _, tc := range []struct {
		name  string
		event agenthooks.EventType
		ran   int
		purge bool
	}{
		{name: "PreToolUse", event: agenthooks.EventPreToolUse},
		{name: "PreToolUsePurged", event: agenthooks.EventPreToolUse, purge: true},
		{name: "PostToolUse", event: agenthooks.EventPostToolUse, ran: 1},
		{name: "PostToolUsePurged", event: agenthooks.EventPostToolUse, ran: 1, purge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			f := newForkCLIJournalFixture(t)
			hooks, consumer := newForkCLIEventHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
				if event.Type == tc.event {
					return http.StatusInternalServerError, secret
				}
				return http.StatusOK, "{}"
			})
			tool := newForkCLITestTool("todo_read")
			tool.run = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
				return fantasy.NewTextResponse(secret), nil
			}
			d := newForkCLITestDispatcher(t, hooks, tool)
			c := f.coordinator(t, d, f.scope(t))
			inv := forkCLITestCall("todo_read", `{}`)

			first := c.Call(ctx, inv)
			require.Error(t, first.Err)
			requireForkCLIError(t, first, forkclitool.CallError, forkclitool.ErrorTurnFailed)
			require.Equal(t, forkclitool.NewError(forkclitool.ErrorTurnFailed, forkCLITurnFailedMessage), first.Result.Error)
			require.False(t, first.Result.Error.Retryable)
			require.Equal(t, forkclitool.ExitToolError, first.Result.Error.ExitCode)
			require.ErrorIs(t, c.Err(), first.Err, "the turn fails before the outcome is recorded")
			// A retry in the failed turn is refused, not replayed.
			requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallCanceled, forkclitool.ErrorCanceled)
			hooksRan := len(consumer.recorded())
			require.Len(t, c.Close().Billed, tc.ran)
			require.Len(t, tool.calls(), tc.ran)

			row, ok := f.row(ctx, t, inv.RequestID)
			require.True(t, ok)
			require.Equal(t, string(forkclitool.EventCompleted), row.State)
			require.NotContains(t, f.stored(ctx, t), secret, "the journal keeps no raw error or content")
			if tc.purge {
				f.purge(ctx, t, inv.RequestID)
			}
			stored, ok := f.row(ctx, t, inv.RequestID)
			require.True(t, ok)

			// Another worker that serves a retry fails its turn too, before
			// it admits any later call.
			other := f.coordinator(t, d, f.scope(t))
			replayed := other.Call(ctx, inv)
			requireForkCLIError(t, replayed, forkclitool.CallError, forkclitool.ErrorTurnFailed)
			require.False(t, replayed.Result.Error.Retryable)
			require.Equal(t, forkclitool.ExitToolError, replayed.Result.Error.ExitCode)
			require.ErrorIs(t, replayed.Err, errForkCLIReplayedTurnFailure)
			require.ErrorIs(t, other.Err(), replayed.Err)
			require.NotContains(t, replayed.Result.Error.Message, secret)
			next := forkCLITestCall("todo_read", `{"n":2}`)
			requireForkCLIError(t, other.Call(ctx, next), forkclitool.CallCanceled, forkclitool.ErrorCanceled)

			require.Len(t, tool.calls(), tc.ran, "the replay runs no tool")
			require.Len(t, consumer.recorded(), hooksRan, "the replay runs no hook")
			require.Empty(t, other.Close().Billed, "the replay bills nothing")
			_, ok = f.row(ctx, t, next.RequestID)
			require.False(t, ok, "a call after the failed turn is never claimed")
			after, ok := f.row(ctx, t, inv.RequestID)
			require.True(t, ok)
			require.Equal(t, stored.LastSeq, after.LastSeq, "a replay records no event")
		})
	}

	// An ordinary tool error is the call's outcome, not a turn failure, on
	// every attempt.
	t.Run("ToolError", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		tool := newForkCLITestTool("todo_read")
		tool.run = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextErrorResponse("the tool broke"), nil
		}
		d := newForkCLITestDispatcher(t, nil, tool)
		c := f.coordinator(t, d, f.scope(t))
		inv := forkCLITestCall("todo_read", `{}`)

		first := c.Call(ctx, inv)
		require.NoError(t, first.Err)
		requireForkCLIError(t, first, forkclitool.CallError, forkclitool.ErrorToolFailed)
		require.NoError(t, c.Err())
		f.purge(ctx, t, inv.RequestID)

		other := f.coordinator(t, d, f.scope(t))
		replayed := other.Call(ctx, inv)
		require.NoError(t, replayed.Err)
		requireForkCLIError(t, replayed, forkclitool.CallError, forkclitool.ErrorToolFailed)
		require.NoError(t, other.Err())
		requireForkCLIError(t, other.Call(ctx, forkCLITestCall("todo_read", `{"n":2}`)), forkclitool.CallError, forkclitool.ErrorToolFailed)
		require.Len(t, tool.calls(), 2, "the next call runs")
	})

	// A turn failure whose outcome the journal does not take reads as
	// uncertain, and the turn still fails.
	t.Run("FinishLost", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		inv := forkCLITestCall("todo_read", `{}`)
		tool := newForkCLITestTool("todo_read")
		other := f.coordinator(t, newForkCLITestDispatcher(t, nil, tool), f.scope(t))
		takeover := make(chan forkCLIOutcome, 1)
		hooks, _ := newForkCLIEventHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
			if event.Type != agenthooks.EventPostToolUse {
				return http.StatusOK, "{}"
			}
			// The lease runs out and another worker takes the call over
			// before the post tool use hook fails.
			f.clock.Advance(forkCLIJournalLease + time.Second)
			takeover <- other.Call(ctx, inv)
			return http.StatusInternalServerError, ""
		})
		scope := f.scope(t)
		scope.RenewEvery = 2 * forkCLIJournalLease
		c := f.coordinator(t, newForkCLITestDispatcher(t, hooks, tool), scope)

		first := c.Call(ctx, inv)
		requireForkCLIError(t, testutil.RequireReceive(ctx, t, takeover), forkclitool.CallUncertain, forkclitool.ErrorUncertain)
		requireForkCLIError(t, first, forkclitool.CallUncertain, forkclitool.ErrorUncertain)
		require.Error(t, first.Err)
		require.ErrorIs(t, c.Err(), first.Err)
		requireForkCLIError(t, c.Call(ctx, forkCLITestCall("todo_read", `{"n":2}`)), forkclitool.CallCanceled, forkclitool.ErrorCanceled)
		require.Len(t, tool.calls(), 1)
	})
}

func TestForkCLIJournalBinding(t *testing.T) {
	t.Parallel()

	t.Run("OtherInput", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		tool := newForkCLITestTool("todo_read")
		c := f.coordinator(t, newForkCLITestDispatcher(t, nil, tool), f.scope(t))
		inv := forkCLITestCall("todo_read", `{"n":1}`)
		require.Equal(t, forkclitool.CallCompleted, c.Call(ctx, inv).Result.Status)

		changed := inv
		changed.Input = json.RawMessage(`{"n":2}`)
		requireForkCLIError(t, c.Call(ctx, changed), forkclitool.CallError, forkclitool.ErrorInvalidInput)
		require.Equal(t, []string{`{"n":1}`}, tool.calls())
	})

	t.Run("UnknownMessage", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		hooks, consumer := newForkCLIHookTrigger(t, nil)
		tool := newForkCLITestTool("todo_read")
		scope := f.scope(t)
		scope.Key.AssistantMessageID = f.msg.ID + 1000
		c := f.coordinator(t, newForkCLITestDispatcher(t, hooks, tool), scope)
		inv := forkCLITestCall("todo_read", `{}`)

		requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallError, forkclitool.ErrorInvalidInput)
		require.Empty(t, tool.calls(), "a call the journal cannot bind does not run")
		require.Empty(t, consumer.recorded())
	})

	t.Run("NoToolID", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		tool := newForkCLITestTool("todo_read")
		c := f.coordinator(t, newForkCLITestDispatcher(t, nil, tool), f.scope(t))
		inv := forkCLITestCall("todo_read", `{}`)
		inv.ToolID = ""

		requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallError, forkclitool.ErrorInvalidInput)
		require.Empty(t, tool.calls())
	})

	t.Run("Canceled", func(t *testing.T) {
		t.Parallel()
		f := newForkCLIJournalFixture(t)
		tool := newForkCLITestTool("todo_read")
		d := newForkCLITestDispatcher(t, nil, tool)
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitLong))
		cancel()
		inv := forkCLITestCall("todo_read", `{}`)

		scope := f.bound(t)
		requireForkCLIError(t, d.dispatch(ctx, f.grant(t, d, scope), inv, nil, scope), forkclitool.CallCanceled, forkclitool.ErrorCanceled)
		require.Empty(t, tool.calls())
		_, ok := f.row(testutil.Context(t, testutil.WaitLong), t, inv.RequestID)
		require.False(t, ok, "a call canceled before the journal took it leaves no record")
	})
}

func TestForkCLIJournalBusy(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	gate := newForkCLIGate(t)
	tool := newForkCLITestTool("todo_read")
	tool.run = func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		if err := gate.wait(ctx); err != nil {
			return fantasy.ToolResponse{}, err
		}
		return fantasy.NewTextResponse("ran todo_read"), nil
	}
	d := newForkCLITestDispatcher(t, nil, tool)
	c := f.coordinator(t, d, f.scope(t))
	other := f.coordinator(t, d, f.scope(t))
	inv := forkCLITestCall("todo_read", `{}`)

	running := goForkCLICall(ctx, c, inv)
	gate.requireStarted(ctx, t)
	requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallError, forkclitool.ErrorBusy)
	requireForkCLIError(t, other.Call(ctx, inv), forkclitool.CallError, forkclitool.ErrorBusy)
	gate.open()

	var first forkCLIOutcome
	select {
	case first = <-running:
	case <-ctx.Done():
		t.Fatal("the call did not end")
	}
	require.Equal(t, forkclitool.CallCompleted, first.Result.Status)
	require.Equal(t, first.Result, other.Call(ctx, inv).Result)
	require.Len(t, tool.calls(), 1)
}

func TestForkCLIJournalLostLease(t *testing.T) {
	t.Parallel()

	// start runs a call whose lease runs out before its first renewal and
	// lets another worker take it over.
	start := func(t *testing.T) (context.Context, forkCLIJournalFixture, *forkCLIGate, forkCLIFakeTool, <-chan forkCLIOutcome, func() forkCLIOutcome) {
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		trap := f.clock.Trap().TickerFunc("forkCLIJournal", "renew")
		t.Cleanup(trap.Close)
		gate := newForkCLIGate(t)
		tool := newForkCLITestTool("todo_read")
		tool.run = func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if err := gate.wait(ctx); err != nil {
				return fantasy.ToolResponse{}, err
			}
			return fantasy.NewTextResponse("ran todo_read"), nil
		}
		d := newForkCLITestDispatcher(t, nil, tool)
		scope := f.scope(t)
		scope.RenewEvery = 2 * forkCLIJournalLease
		inv := forkCLITestCall("todo_read", `{}`)

		running := goForkCLICall(ctx, f.coordinator(t, d, scope), inv)
		trap.MustWait(ctx).MustRelease(ctx)
		gate.requireStarted(ctx, t)
		f.clock.Advance(forkCLIJournalLease + time.Second).MustWait(ctx)

		other := f.coordinator(t, d, f.scope(t))
		lost := other.Call(ctx, inv)
		requireForkCLIError(t, lost, forkclitool.CallUncertain, forkclitool.ErrorUncertain)
		retry := func() forkCLIOutcome {
			row, ok := f.row(ctx, t, inv.RequestID)
			require.True(t, ok)
			require.Equal(t, string(forkclitool.EventUncertain), row.State)
			return other.Call(ctx, inv)
		}
		require.Equal(t, lost.Result, retry().Result)
		return ctx, f, gate, tool, running, retry
	}
	wait := func(ctx context.Context, t *testing.T, running <-chan forkCLIOutcome) forkCLIOutcome {
		t.Helper()
		select {
		case out := <-running:
			return out
		case <-ctx.Done():
			t.Fatal("the call did not end")
			return forkCLIOutcome{}
		}
	}

	t.Run("Renewal", func(t *testing.T) {
		t.Parallel()
		ctx, f, _, tool, running, retry := start(t)
		lost := retry()

		// The renewal fails, which stops the call.
		f.clock.Advance(forkCLIJournalLease - time.Second).MustWait(ctx)
		requireForkCLIError(t, wait(ctx, t, running), forkclitool.CallUncertain, forkclitool.ErrorUncertain)
		require.Equal(t, lost.Result, retry().Result, "the takeover's outcome stands")
		require.Len(t, tool.calls(), 1)
	})

	t.Run("Finish", func(t *testing.T) {
		t.Parallel()
		ctx, _, gate, tool, running, retry := start(t)
		lost := retry()

		// The tool completes before the renewal notices. Its outcome cannot
		// be recorded, so the call is uncertain although the tool completed.
		gate.open()
		requireForkCLIError(t, wait(ctx, t, running), forkclitool.CallUncertain, forkclitool.ErrorUncertain)
		require.Equal(t, lost.Result, retry().Result, "the takeover's outcome stands")
		require.Len(t, tool.calls(), 1)
	})
}

func TestForkCLIJournalReconcile(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	tool := newForkCLITestTool("todo_read")
	scope := f.scope(t)
	inv := forkCLITestCall("todo_read", `{}`)

	// A worker claimed the call, linked a child to it and was lost.
	start := scope.start(inv)
	start.Owner = uuid.New()
	claimed, err := f.journal.Begin(ctx, start)
	require.NoError(t, err)
	require.NoError(t, f.journal.Associate(ctx, start.Key, claimed.Fence, forkclitool.Association{Kind: "chat", ID: uuid.NewString()}))
	f.clock.Advance(forkCLIJournalLease + time.Second).MustWait(ctx)

	c := f.coordinator(t, newForkCLITestDispatcher(t, nil, tool), scope)
	outcome := c.Call(ctx, inv)
	requireForkCLIError(t, outcome, forkclitool.CallUncertain, forkclitool.ErrorUncertain)
	require.Empty(t, tool.calls(), "a lost call that created work does not run again")
	require.Equal(t, outcome.Result, c.Call(ctx, inv).Result)
	row, ok := f.row(ctx, t, inv.RequestID)
	require.True(t, ok)
	require.Equal(t, string(forkclitool.EventUncertain), row.State)
}

// TestForkCLIJournalReplayRestoresState covers a retry that a worker serves
// without having run the call. The replay takes the call's place among the
// script's calls, so later calls halt and read prior results as they do on
// the worker that ran it. It runs no tool or hook and bills nothing.
func TestForkCLIJournalReplayRestoresState(t *testing.T) {
	t.Parallel()

	newTool := func() forkCLIHaltingTestTool {
		tool := forkCLIHaltingTestTool{forkCLISerialTestTool{newForkCLITestTool("process_signal")}}
		tool.params = map[string]any{"step": map[string]any{"type": "string"}}
		tool.required = []string{"step"}
		return tool
	}
	requireHalted := func(t *testing.T, outcome forkCLIOutcome) {
		t.Helper()
		requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorToolFailed)
		require.Equal(t, forkCLIHaltedText, outcome.Result.Error.Message)
	}
	requireStoredError := func(t *testing.T, outcome forkCLIOutcome, raw string, purged bool) {
		t.Helper()
		requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorToolFailed)
		if purged {
			require.Equal(t, "the recorded error was purged", outcome.Result.Error.Message)
			return
		}
		require.Equal(t, raw, outcome.Result.Error.Message)
	}

	for _, purge := range []bool{false, true} {
		name := "Halting"
		if purge {
			name = "HaltingPurged"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			f := newForkCLIJournalFixture(t)
			hooks, consumer := newForkCLIHookTrigger(t, nil)
			tool := newTool()
			tool.run = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
				return fantasy.NewTextErrorResponse("missed the button"), nil
			}
			d := newForkCLITestDispatcher(t, hooks, tool)
			inv := forkCLITestCall("process_signal", `{"step":"1"}`)
			requireStoredError(t, f.coordinator(t, d, f.scope(t)).Call(ctx, inv), "missed the button", false)
			if purge {
				f.purge(ctx, t, inv.RequestID)
			}
			hooksRan := len(consumer.recorded())

			c := f.coordinator(t, d, f.scope(t))
			replay := c.Call(ctx, inv)
			requireStoredError(t, replay, "missed the button", purge)
			require.Empty(t, replay.HookResults)
			require.Nil(t, replay.Billed)
			require.Len(t, consumer.recorded(), hooksRan, "a replay runs no hook")

			requireHalted(t, c.Call(ctx, forkCLITestCall("process_signal", `{"step":"2"}`)))
			require.Len(t, tool.calls(), 1, "the tool ran once, before the retry")
			require.Empty(t, c.Close().Billed, "the worker that replayed bills nothing")
		})
	}

	for _, linked := range []bool{false, true} {
		// A lost call ends in the journal on the retry, or, when it linked
		// work, is reconciled by the worker that retries it.
		name := "LostCallHalts"
		if linked {
			name = "ReconciledCallHalts"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			f := newForkCLIJournalFixture(t)
			tool := newTool()
			scope := f.scope(t)
			inv := forkCLITestCall("process_signal", `{"step":"1"}`)
			start := scope.start(inv)
			start.Owner = uuid.New()
			claimed, err := f.journal.Begin(ctx, start)
			require.NoError(t, err)
			if linked {
				require.NoError(t, f.journal.Associate(ctx, start.Key, claimed.Fence, forkclitool.Association{Kind: "chat", ID: uuid.NewString()}))
			}
			f.clock.Advance(forkCLIJournalLease + time.Second).MustWait(ctx)

			c := f.coordinator(t, newForkCLITestDispatcher(t, nil, tool), scope)
			requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallUncertain, forkclitool.ErrorUncertain)
			requireHalted(t, c.Call(ctx, forkCLITestCall("process_signal", `{"step":"2"}`)))
			require.Empty(t, tool.calls(), "a lost call may have run, so later calls halt")
		})
	}

	t.Run("HookDenialHalts", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		hooks, consumer := newForkCLIHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
			if strings.Contains(event.Input, `"1"`) {
				return http.StatusOK, `{"permission":{"decision":"deny","reason":"not now"}}`
			}
			return http.StatusOK, "{}"
		})
		tool := newTool()
		d := newForkCLITestDispatcher(t, hooks, tool)
		inv := forkCLITestCall("process_signal", `{"step":"1"}`)
		requireForkCLIError(t, f.coordinator(t, d, f.scope(t)).Call(ctx, inv), forkclitool.CallDenied, forkclitool.ErrorDenied)
		hooksRan := len(consumer.recorded())

		// A hook denies a call after a worker claimed it, so the call took
		// its place and halts the tool as it did when it ran.
		c := f.coordinator(t, d, f.scope(t))
		requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallDenied, forkclitool.ErrorDenied)
		require.Len(t, consumer.recorded(), hooksRan, "a replay runs no hook")
		requireHalted(t, c.Call(ctx, forkCLITestCall("process_signal", `{"step":"2"}`)))
		require.Empty(t, tool.calls())
	})

	t.Run("CompletedDoesNotHalt", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		tool := newTool()
		d := newForkCLITestDispatcher(t, nil, tool)
		inv := forkCLITestCall("process_signal", `{"step":"1"}`)
		require.Equal(t, forkclitool.CallCompleted, f.coordinator(t, d, f.scope(t)).Call(ctx, inv).Result.Status)

		c := f.coordinator(t, d, f.scope(t))
		require.Equal(t, forkclitool.CallCompleted, c.Call(ctx, inv).Result.Status)
		require.Equal(t, forkclitool.CallCompleted, c.Call(ctx, forkCLITestCall("process_signal", `{"step":"2"}`)).Result.Status)
		require.Len(t, tool.calls(), 2)
	})

	t.Run("PolicyRefusalDoesNotHalt", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		tool := newTool()
		d := newForkCLITestDispatcher(t, nil, tool)
		d.Classify = nil
		inv := forkCLITestCall("process_signal", `{"step":"1"}`)
		requireForkCLIError(t, f.coordinator(t, d, f.scope(t)).Call(ctx, inv), forkclitool.CallDenied, forkclitool.ErrorUnavailable)

		// A refusal took no place among the calls, so its replay halts
		// nothing.
		d.Classify = func(forkCLIToolIdentity) forkCLIAuthority { return forkCLIAuthorityScript }
		c := f.coordinator(t, d, f.scope(t))
		requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallDenied, forkclitool.ErrorUnavailable)
		require.Equal(t, forkclitool.CallCompleted, c.Call(ctx, forkCLITestCall("process_signal", `{"step":"2"}`)).Result.Status)
		require.Len(t, tool.calls(), 1)
	})

	t.Run("JournalRefusalDoesNotHalt", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		gate := newForkCLIGate(t)
		tool := newTool()
		tool.run = func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if strings.Contains(call.Input, `"1"`) {
				if err := gate.wait(ctx); err != nil {
					return fantasy.ToolResponse{}, err
				}
			}
			return fantasy.NewTextResponse("done"), nil
		}
		d := newForkCLITestDispatcher(t, nil, tool)
		inv := forkCLITestCall("process_signal", `{"step":"1"}`)
		running := goForkCLICall(ctx, f.coordinator(t, d, f.scope(t)), inv)
		gate.requireStarted(ctx, t)

		// The journal refuses a call that another worker runs. The refusal
		// says nothing of how that call ends, so it halts nothing.
		c := f.coordinator(t, d, f.scope(t))
		requireForkCLIError(t, c.Call(ctx, inv), forkclitool.CallError, forkclitool.ErrorBusy)
		require.Equal(t, forkclitool.CallCompleted, c.Call(ctx, forkCLITestCall("process_signal", `{"step":"2"}`)).Result.Status)
		gate.open()
		require.Equal(t, forkclitool.CallCompleted, testutil.RequireReceive(ctx, t, running).Result.Status)
	})

	for _, purge := range []bool{false, true} {
		name := "OrderedPrior"
		if purge {
			name = "OrderedPriorPurged"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			f := newForkCLIJournalFixture(t)
			gate := newForkCLIGate(t)
			gate.open()
			child := uuid.New()
			message, wait, tools := newForkCLISubagentTools(gate, child, true)
			d := newForkCLITestDispatcher(t, nil, tools...)
			key := forkSubagentOrderKey(forkCLISubagentInput(child))
			sent := forkCLISubagentCall(messageAgentToolName, forkCLISubagentInput(child))
			ran := f.coordinator(t, d, f.scope(t))
			requireStoredError(t, ran.Call(ctx, sent), "the child is gone", false)
			if purge {
				f.purge(ctx, t, sent.RequestID)
			}

			c := f.coordinator(t, d, f.scope(t))
			requireStoredError(t, c.Call(ctx, sent), "the child is gone", purge)
			// A worker that already holds the call's result adds no second
			// one on a retry.
			requireStoredError(t, c.Call(ctx, sent), "the child is gone", purge)
			requireStoredError(t, ran.Call(ctx, sent), "the child is gone", purge)
			for _, held := range []*forkCLICoordinator{ran, c} {
				held.mu.Lock()
				prior := len(held.keyResults[key])
				held.mu.Unlock()
				require.Equal(t, 1, prior)
			}

			refused := c.Call(ctx, forkCLISubagentCall("wait_agent", forkCLISubagentInput(child)))
			requireForkCLIError(t, refused, forkclitool.CallError, forkclitool.ErrorToolFailed)
			require.Contains(t, refused.Result.Error.Message, "did not wait")
			if purge {
				require.Contains(t, refused.Result.Error.Message, "the recorded error was purged")
				require.NotContains(t, refused.Result.Error.Message, "the child is gone")
			} else {
				require.Contains(t, refused.Result.Error.Message, "the child is gone")
			}
			require.Empty(t, wait.calls())
			require.Len(t, message.calls(), 1, "message_agent ran once, before the retry")
		})
	}

	// A replayed turn failure fails the turn at once, even while a call it is
	// ordered after still runs, so that call is canceled and nothing later is
	// admitted.
	t.Run("TurnFailureBeforePrior", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		hooks, consumer := newForkCLIHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
			if event.ToolName == "wait_agent" {
				return http.StatusInternalServerError, "hook down"
			}
			return http.StatusOK, "{}"
		})
		gate := newForkCLIGate(t)
		child := uuid.New()
		message, wait, tools := newForkCLISubagentTools(gate, child, false)
		d := newForkCLITestDispatcher(t, hooks, tools...)
		waited := forkCLISubagentCall("wait_agent", forkCLISubagentInput(child))
		first := f.coordinator(t, d, f.scope(t))
		requireForkCLIError(t, first.Call(ctx, waited), forkclitool.CallError, forkclitool.ErrorTurnFailed)
		first.Close()
		hooksRan := len(consumer.recorded())

		c := f.coordinator(t, d, f.scope(t))
		running := goForkCLICall(ctx, c, forkCLISubagentCall(messageAgentToolName, forkCLISubagentInput(child)))
		gate.requireStarted(ctx, t)
		short := testutil.Context(t, testutil.WaitShort)
		replayed := testutil.RequireReceive(short, t, goForkCLICall(ctx, c, waited))
		requireForkCLIError(t, replayed, forkclitool.CallError, forkclitool.ErrorTurnFailed)
		require.ErrorIs(t, c.Err(), errForkCLIReplayedTurnFailure)
		canceled := testutil.RequireReceive(short, t, running)
		require.NotEqual(t, forkclitool.CallCompleted, canceled.Result.Status, "the failed turn cancels the running call")
		requireForkCLIError(t, c.Call(ctx, forkCLISubagentCall(messageAgentToolName, forkCLISubagentInput(uuid.New()))), forkclitool.CallCanceled, forkclitool.ErrorCanceled)

		require.Empty(t, wait.calls())
		require.Len(t, message.calls(), 1)
		require.Len(t, consumer.recorded(), hooksRan+1, "only the running call's pre hook ran")
	})
}
