package chatd

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIControlFixture is a detached turn whose bash call call_bash runs
// a server control action through the journal of f.
type forkCLIControlFixture struct {
	f        forkCLIJournalFixture
	d        *forkCLIDispatcher
	tools    []forkCLIFakeTool
	consumer *forkCLIHookConsumer
}

func newForkCLIControlFixture(t *testing.T, respond func(forkCLIHookEvent) (int, string), extra ...string) forkCLIControlFixture {
	t.Helper()
	d, tools := newForkCLIForegroundDispatcher(t, extra...)
	hooks, consumer := newForkCLIHookTrigger(t, respond)
	d.Hooks = hooks
	f := newForkCLIJournalFixture(t)
	d.Env.Chat = f.chat
	d.Scope.ActorID, d.Scope.OrganizationID, d.Scope.ChatID = f.chat.OwnerID, f.chat.OrganizationID, f.chat.ID
	return forkCLIControlFixture{f: f, d: d, tools: tools, consumer: consumer}
}

func (c forkCLIControlFixture) call(t *testing.T, command string) forkCLIControlCall {
	t.Helper()
	return forkCLIControlCall{
		Shell:   forkCLIShellDetached,
		Call:    fantasy.ToolCallContent{ToolCallID: "call_bash", ToolName: forkCLIBashToolName, Input: forkCLIShellJSON(t, command)},
		Journal: c.f.scope(t),
	}
}

// requestID is the request ID of the control action of call_bash.
func (c forkCLIControlFixture) requestID() uuid.UUID {
	return forkCLIControlRequestID(c.f.chat.ID, c.f.msg.ID, "call_bash")
}

func (c forkCLIControlFixture) tool(name string) forkCLIFakeTool {
	for _, tool := range c.tools {
		if tool.name == name {
			return tool
		}
	}
	panic("no test tool " + name)
}

type forkCLITestBilling struct {
	mu     sync.Mutex
	starts []int
	ends   []int
}

func (b *forkCLITestBilling) RecordStart(i int, _ time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.starts = append(b.starts, i)
}

func (b *forkCLITestBilling) RecordComplete(i int, _ time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ends = append(b.ends, i)
}

func TestForkCLIControlRequestID(t *testing.T) {
	t.Parallel()
	chat := uuid.New()
	id := forkCLIControlRequestID(chat, 7, "call_a")
	require.Equal(t, id, forkCLIControlRequestID(chat, 7, "call_a"), "every attempt of a call claims the same row")
	require.NotEqual(t, id, forkCLIControlRequestID(chat, 7, "call_b"))
	require.NotEqual(t, id, forkCLIControlRequestID(chat, 8, "call_a"))
	require.NotEqual(t, id, forkCLIControlRequestID(uuid.New(), 7, "call_a"))
}

// TestForkCLIControlRuns runs a server control action from a detached
// turn once, with its hooks under its own name, and replays it after.
func TestForkCLIControlRuns(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	c := newForkCLIControlFixture(t, nil)
	var (
		mu    sync.Mutex
		parts []codersdk.ChatMessagePart
	)
	billing := &forkCLITestBilling{}
	call := c.call(t, `coder tool create_workspace --json '{}'`)
	call.ToolID = "builtin:create_workspace"
	call.Publish = func(_ codersdk.ChatMessageRole, part codersdk.ChatMessagePart) {
		mu.Lock()
		defer mu.Unlock()
		parts = append(parts, part)
	}
	call.Billing, call.BillingIndex = billing, 3

	first := c.d.control(ctx, call)
	require.NoError(t, first.Err)
	require.True(t, first.claimed)
	require.Equal(t, forkclitool.CallCompleted, first.Result.Status)
	require.Equal(t, c.requestID(), first.Result.RequestID)
	require.Equal(t, "builtin:create_workspace", first.Result.ToolID)
	require.Equal(t, []forkclitool.Content{{Type: "text", Text: "ran create_workspace"}}, first.Result.Content)
	require.Equal(t, []string{`{}`}, c.tool("create_workspace").calls())

	events := c.consumer.recorded()
	require.Len(t, events, 2)
	require.Equal(t, agenthooks.EventPreToolUse, events[0].Type)
	require.Equal(t, agenthooks.EventPostToolUse, events[1].Type)
	for _, event := range events {
		require.Equal(t, "create_workspace", event.ToolName, "hooks see the bound tool")
		require.Equal(t, c.requestID().String(), event.ToolUseID)
	}

	mu.Lock()
	require.NotEmpty(t, parts)
	for _, part := range parts {
		require.Equal(t, "call_bash", part.ToolCallID, "parts address the bash call")
		require.Equal(t, forkCLIBashToolName, part.ToolName)
	}
	mu.Unlock()
	billing.mu.Lock()
	require.Equal(t, []int{3}, billing.starts)
	require.Equal(t, []int{3}, billing.ends)
	billing.mu.Unlock()

	row, ok := c.f.row(ctx, t, c.requestID())
	require.True(t, ok)
	require.Equal(t, string(forkclitool.EventCompleted), row.State)

	// A retry of the bash call, in this worker or another, replays.
	again := c.d.control(ctx, c.call(t, `coder tool create_workspace --json '{}'`))
	require.NoError(t, again.Err)
	require.False(t, again.claimed)
	require.Equal(t, first.Result, again.Result)
	require.Empty(t, again.HookResults)
	require.Len(t, c.tool("create_workspace").calls(), 1, "the tool ran once")
	require.Len(t, c.consumer.recorded(), 2, "a replay runs no hook")
}

// TestForkCLIControlBootstrap runs the bootstrap tool, which admitShell
// also routes to the server, with the input its pre tool use hook left.
func TestForkCLIControlBootstrap(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	c := newForkCLIControlFixture(t, func(event forkCLIHookEvent) (int, string) {
		if event.ToolName != forkCLIListTemplates {
			return http.StatusOK, "{}"
		}
		return http.StatusOK, forkCLIAllowOverride(`{"query":"b"}`)
	})
	// A turn without a workspace has no grant scope. The chat still binds.
	c.d.Scope = forkCLIGrantScope{}
	out := c.d.control(ctx, c.call(t, `coder tool list_templates --query a`))
	require.NoError(t, out.Err)
	require.True(t, out.claimed)
	require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
	require.Equal(t, []string{`{"query":"b"}`}, c.tool(forkCLIListTemplates).calls())
	require.Equal(t, `{"query":"a"}`, c.consumer.recorded()[0].Input)
}

// TestForkCLIControlPauseRuns runs a pause name, which the step used to
// refuse, and records the completed call under the builtin's tool ID.
func TestForkCLIControlPauseRuns(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	c := newForkCLIControlFixture(t, nil)
	out := c.d.control(ctx, c.call(t, `coder tool ask_user_question --question hi`))
	require.NoError(t, out.Err)
	require.True(t, out.claimed)
	require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
	require.Equal(t, forkCLIControlPauseToolID(askUserQuestionToolName), out.Result.ToolID)
	require.Equal(t, []string{`{"question":"hi"}`}, c.tool(askUserQuestionToolName).calls())
	row, ok := c.f.row(ctx, t, c.requestID())
	require.True(t, ok)
	require.Equal(t, string(forkclitool.EventCompleted), row.State)
	require.Equal(t, "builtin:"+askUserQuestionToolName, row.ToolID)
}

// TestForkCLIControlRefuses refuses every call that is not a server control
// action this path runs. None claims a row, runs a hook or runs a tool.
func TestForkCLIControlRefuses(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		extra []string
		edit  func(t *testing.T, c forkCLIControlFixture, call *forkCLIControlCall)
		code  forkclitool.ErrorCode
	}{
		{name: "ClientTool", code: forkclitool.ErrorUnavailable, edit: func(t *testing.T, _ forkCLIControlFixture, call *forkCLIControlCall) {
			call.Call.Input = forkCLIShellJSON(t, `coder tool client_tool --json '{}'`)
		}},
		{name: "Script", extra: []string{chattool.ExecuteToolName}, code: forkclitool.ErrorUnavailable, edit: func(t *testing.T, _ forkCLIControlFixture, call *forkCLIControlCall) {
			call.Shell = forkCLIShellReady
			call.Call.Input = forkCLIShellJSON(t, `coder tool read_file --path /tmp/x | head`)
		}},
		{name: "NoShell", extra: []string{chattool.ExecuteToolName}, code: forkclitool.ErrorUnavailable, edit: func(t *testing.T, _ forkCLIControlFixture, call *forkCLIControlCall) {
			call.Call.Input = forkCLIShellJSON(t, `coder tool attach_file --json '{}'`)
		}},
		{name: "Discovery", code: forkclitool.ErrorUnavailable, edit: func(t *testing.T, _ forkCLIControlFixture, call *forkCLIControlCall) {
			call.Call.Input = forkCLIShellJSON(t, `coder tool create_workspace --help`)
		}},
		{name: "Compound", code: forkclitool.ErrorStandalone, edit: func(t *testing.T, _ forkCLIControlFixture, call *forkCLIControlCall) {
			call.Call.Input = forkCLIShellJSON(t, `coder tool create_workspace && echo ok`)
		}},
		{name: "OtherTool", code: forkclitool.ErrorUnavailable, edit: func(_ *testing.T, _ forkCLIControlFixture, call *forkCLIControlCall) {
			call.ToolID = "builtin:" + forkCLIListTemplates
		}},
		{name: "BadInput", code: forkclitool.ErrorInvalidInput, edit: func(_ *testing.T, _ forkCLIControlFixture, call *forkCLIControlCall) {
			call.Call.Input = `{"command":1}`
		}},
		{name: "NotBash", code: forkclitool.ErrorInvalidInput, edit: func(_ *testing.T, _ forkCLIControlFixture, call *forkCLIControlCall) {
			call.Call.ToolName = "create_workspace"
		}},
		{name: "OtherCall", code: forkclitool.ErrorInternal, edit: func(_ *testing.T, _ forkCLIControlFixture, call *forkCLIControlCall) {
			call.Call.ToolCallID = "call_other"
		}},
		{name: "NoJournal", code: forkclitool.ErrorInternal, edit: func(_ *testing.T, _ forkCLIControlFixture, call *forkCLIControlCall) {
			call.Journal = nil
		}},
		// The journal key stays valid in the cases below, so only the scope
		// check keeps the call from claiming a row under it.
		{name: "OtherChat", code: forkclitool.ErrorInternal, edit: func(_ *testing.T, c forkCLIControlFixture, _ *forkCLIControlCall) {
			c.d.Env.Chat.ID = uuid.New()
		}},
		{name: "NoChat", code: forkclitool.ErrorInternal, edit: func(_ *testing.T, c forkCLIControlFixture, _ *forkCLIControlCall) {
			c.d.Env.Chat.ID, c.d.Scope.ChatID = uuid.Nil, uuid.Nil
		}},
		{name: "OtherScopeChat", code: forkclitool.ErrorInternal, edit: func(_ *testing.T, c forkCLIControlFixture, _ *forkCLIControlCall) {
			c.d.Scope.ChatID = uuid.New()
		}},
		{name: "OtherChatOrganization", code: forkclitool.ErrorInternal, edit: func(_ *testing.T, c forkCLIControlFixture, _ *forkCLIControlCall) {
			c.d.Env.Chat.OrganizationID = uuid.New()
		}},
		{name: "OtherScopeOrganization", code: forkclitool.ErrorInternal, edit: func(_ *testing.T, c forkCLIControlFixture, _ *forkCLIControlCall) {
			c.d.Scope.OrganizationID = uuid.New()
		}},
		{name: "OtherActor", code: forkclitool.ErrorInternal, edit: func(_ *testing.T, c forkCLIControlFixture, _ *forkCLIControlCall) {
			c.d.Scope.ActorID = uuid.New()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			c := newForkCLIControlFixture(t, nil, tc.extra...)
			call := c.call(t, `coder tool create_workspace --json '{}'`)
			tc.edit(t, c, &call)
			out := c.d.control(ctx, call)
			requireForkCLIError(t, out, forkclitool.CallError, tc.code)
			require.False(t, out.claimed)
			require.NoError(t, out.Err)
			requireForkCLINoneRan(t, c.tools)
			require.Empty(t, c.consumer.recorded())
			_, ok := c.f.row(ctx, t, c.requestID())
			require.False(t, ok, "a refused call claims no row")
		})
	}
}

// TestForkCLIControlScriptsStillRefused shows the control path loosens no
// grant: a script that names the same action is still refused.
func TestForkCLIControlScriptsStillRefused(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	c := newForkCLIControlFixture(t, nil, chattool.ExecuteToolName)
	out := c.d.Dispatch(ctx, forkCLITestGrant(t, c.d), forkCLITestCall("create_workspace", `{}`))
	requireForkCLIError(t, out, forkclitool.CallError, forkclitool.ErrorStandalone)
	requireForkCLINoneRan(t, c.tools)
	require.Empty(t, c.consumer.recorded())
}

// TestForkCLIControlCrash covers a call an earlier attempt claimed.
func TestForkCLIControlCrash(t *testing.T) {
	t.Parallel()
	command := `coder tool create_workspace --json '{}'`
	claimEarlier := func(ctx context.Context, t *testing.T, c forkCLIControlFixture) {
		t.Helper()
		scope := c.f.bound(t)
		_, err := scope.journal.Begin(ctx, scope.start(forkCLIInvocation{
			RequestID: c.requestID(), ToolID: "builtin:create_workspace", Input: []byte(`{}`),
		}))
		require.NoError(t, err)
	}

	t.Run("LiveLease", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c := newForkCLIControlFixture(t, nil)
		claimEarlier(ctx, t, c)
		out := c.d.control(ctx, c.call(t, command))
		requireForkCLIError(t, out, forkclitool.CallError, forkclitool.ErrorBusy)
		require.False(t, out.claimed)
		requireForkCLINoneRan(t, c.tools)
		require.Empty(t, c.consumer.recorded())
	})

	t.Run("ExpiredLease", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c := newForkCLIControlFixture(t, nil)
		claimEarlier(ctx, t, c)
		c.f.clock.Advance(forkCLIJournalLease + time.Second).MustWait(ctx)
		out := c.d.control(ctx, c.call(t, command))
		requireForkCLIError(t, out, forkclitool.CallUncertain, forkclitool.ErrorUncertain)
		require.False(t, out.claimed)
		requireForkCLINoneRan(t, c.tools)
		require.Empty(t, c.consumer.recorded(), "a lost call runs no hook")
		row, ok := c.f.row(ctx, t, c.requestID())
		require.True(t, ok)
		require.Equal(t, string(forkclitool.EventUncertain), row.State)
	})
}

// TestForkCLIControlClaimTx claims the call in the caller's transaction.
// A transaction that fails refuses the call without running it: canceled
// when the task lost the chat, internal when it failed for another reason
// and rolled back, and uncertain when the claim committed although the
// transaction reported an error. Only the uncertain claim leaves a row.
func TestForkCLIControlClaimTx(t *testing.T) {
	t.Parallel()
	command := `coder tool create_workspace --json '{}'`
	fenced := errors.Join(errTaskExpectedExit, xerrors.New("the generation moved"))
	failed := xerrors.New("the database went away")
	commits := func(db database.Store) func(context.Context, func(forkdb.Store) error) error {
		return func(_ context.Context, claim func(forkdb.Store) error) error {
			return forkdb.InTx(db, func(_ database.Store, tx forkdb.Store) error { return claim(tx) }, nil)
		}
	}
	before := func(err error) func(database.Store) func(context.Context, func(forkdb.Store) error) error {
		return func(database.Store) func(context.Context, func(forkdb.Store) error) error {
			return func(context.Context, func(forkdb.Store) error) error { return err }
		}
	}
	after := func(fail error) func(database.Store) func(context.Context, func(forkdb.Store) error) error {
		return func(db database.Store) func(context.Context, func(forkdb.Store) error) error {
			return func(_ context.Context, claim func(forkdb.Store) error) error {
				return forkdb.InTx(db, func(_ database.Store, tx forkdb.Store) error {
					if err := claim(tx); err != nil {
						return err
					}
					return fail
				}, nil)
			}
		}
	}
	cases := []struct {
		name    string
		claimTx func(db database.Store) func(context.Context, func(forkdb.Store) error) error
		status  forkclitool.CallStatus
		code    forkclitool.ErrorCode
		row     bool
	}{
		{name: "Commits", claimTx: commits, status: forkclitool.CallCompleted, row: true},
		{name: "FencedBefore", claimTx: before(fenced), status: forkclitool.CallCanceled, code: forkclitool.ErrorCanceled},
		{name: "FencedAfter", claimTx: after(fenced), status: forkclitool.CallCanceled, code: forkclitool.ErrorCanceled},
		{name: "FailsBefore", claimTx: before(failed), status: forkclitool.CallError, code: forkclitool.ErrorInternal},
		{name: "FailsAfter", claimTx: after(failed), status: forkclitool.CallError, code: forkclitool.ErrorInternal},
		{name: "CommitUnknown", claimTx: func(db database.Store) func(context.Context, func(forkdb.Store) error) error {
			return func(ctx context.Context, claim func(forkdb.Store) error) error {
				if err := commits(db)(ctx, claim); err != nil {
					return err
				}
				return failed
			}
		}, status: forkclitool.CallUncertain, code: forkclitool.ErrorUncertain, row: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			c := newForkCLIControlFixture(t, nil)
			call := c.call(t, command)
			call.Journal.ClaimTx = tc.claimTx(c.f.db)
			out := c.d.control(ctx, call)
			_, ok := c.f.row(ctx, t, c.requestID())
			require.Equal(t, tc.row, ok)
			if tc.status == forkclitool.CallCompleted {
				require.True(t, out.claimed)
				require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
				require.Len(t, c.tool("create_workspace").calls(), 1)
				require.Len(t, c.consumer.recorded(), 2)
				return
			}
			requireForkCLIError(t, out, tc.status, tc.code)
			require.False(t, out.claimed)
			requireForkCLINoneRan(t, c.tools)
			require.Empty(t, c.consumer.recorded())
			if tc.code != forkclitool.ErrorInternal {
				return
			}
			// The call did not run and left nothing, so a retry runs it.
			retry := c.call(t, command)
			retry.Journal.ClaimTx = commits(c.f.db)
			out = c.d.control(ctx, retry)
			require.True(t, out.claimed)
			require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
			require.Len(t, c.tool("create_workspace").calls(), 1)
		})
	}
}

func TestForkCLIReaddressParts(t *testing.T) {
	t.Parallel()
	require.Nil(t, forkCLIReaddressParts(nil, "inner", fantasy.ToolCallContent{}))
	var got []codersdk.ChatMessagePart
	publish := forkCLIReaddressParts(func(_ codersdk.ChatMessageRole, part codersdk.ChatMessagePart) {
		got = append(got, part)
	}, "inner", fantasy.ToolCallContent{ToolCallID: "call_bash", ToolName: forkCLIBashToolName})
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{ToolCallID: "inner", ToolName: "create_workspace"})
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{ToolCallID: "other", ToolName: "other"})
	require.Equal(t, []codersdk.ChatMessagePart{
		{ToolCallID: "call_bash", ToolName: forkCLIBashToolName},
		{ToolCallID: "other", ToolName: "other"},
	}, got)
}
