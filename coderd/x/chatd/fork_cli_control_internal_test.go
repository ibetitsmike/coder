package chatd

import (
	"context"
	"encoding/json"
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
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/messagepartbuffer"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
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
			call.Call.Input = forkCLIShellJSON(t, `coder tool execute --json '{}'`)
		}},
		{name: "Discovery", code: forkclitool.ErrorUnavailable, edit: func(t *testing.T, _ forkCLIControlFixture, call *forkCLIControlCall) {
			call.Call.Input = forkCLIShellJSON(t, `coder tool create_workspace --help`)
		}},
		{name: "Compound", code: forkclitool.ErrorStandalone, edit: func(t *testing.T, _ forkCLIControlFixture, call *forkCLIControlCall) {
			call.Call.Input = forkCLIShellJSON(t, `coder tool create_workspace && echo ok`)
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
	result := codersdk.ChatMessagePartTypeToolResult
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{ToolCallID: "inner", ToolName: "create_workspace"})
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{ToolCallID: "other", ToolName: "other"})
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{Type: result, ToolCallID: "inner", ToolName: "create_workspace", Result: json.RawMessage(`{}`)})
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{Type: result, ToolCallID: "inner", ToolName: "advisor", ResultDelta: "a"})
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{Type: result, ToolCallID: "inner", ToolName: "advisor", ReasoningDelta: "r"})
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{Type: result, ToolCallID: "inner", ToolName: "advisor", ResultReset: true})
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{Type: result, ToolCallID: "inner", ToolName: "acp_wait_agent", Result: json.RawMessage(`{}`)})
	require.Equal(t, []codersdk.ChatMessagePart{
		{ToolCallID: "call_bash", ToolName: forkCLIBashToolName},
		{ToolCallID: "other", ToolName: "other"},
		{Type: result, ToolCallID: "call_bash", ToolName: forkCLIBashToolName, Result: json.RawMessage(`{}`)},
		{Type: result, ToolCallID: "call_bash", ToolName: "advisor", ResultDelta: "a"},
		{Type: result, ToolCallID: "call_bash", ToolName: "advisor", ReasoningDelta: "r"},
		{Type: result, ToolCallID: "call_bash", ToolName: "advisor", ResultReset: true},
		{Type: result, ToolCallID: "call_bash", ToolName: "acp_wait_agent", Result: json.RawMessage(`{}`)},
	}, got, "a part only the user reads keeps the inner name")
}

// TestForkCLIDropToolResult drops the inner call's model result and keeps
// what only the user reads.
func TestForkCLIDropToolResult(t *testing.T) {
	t.Parallel()
	require.Nil(t, forkCLIDropToolResult(nil, "inner", fantasy.ToolCallContent{}))
	var got []codersdk.ChatMessagePart
	publish := forkCLIDropToolResult(func(_ codersdk.ChatMessageRole, part codersdk.ChatMessagePart) {
		got = append(got, part)
	}, "inner", fantasy.ToolCallContent{ToolCallID: "call_bash", ToolName: forkCLIBashToolName})
	result := codersdk.ChatMessagePartTypeToolResult
	publish(codersdk.ChatMessageRoleAssistant, codersdk.ChatMessagePart{Type: codersdk.ChatMessagePartTypeText, ToolCallID: "inner", ToolName: "create_workspace"})
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{Type: result, ToolCallID: "inner", ToolName: "create_workspace", Result: json.RawMessage(`{}`)})
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{Type: result, ToolCallID: "other", ToolName: "other", Result: json.RawMessage(`{}`)})
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{Type: result, ToolCallID: "inner", ToolName: "advisor", ResultDelta: "a"})
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{Type: result, ToolCallID: "inner", ToolName: "advisor", Result: json.RawMessage(`{}`)})
	publish(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{Type: result, ToolCallID: "inner", ToolName: "acp_wait_agent", Result: json.RawMessage(`{}`)})
	require.Equal(t, []codersdk.ChatMessagePart{
		{Type: codersdk.ChatMessagePartTypeText, ToolCallID: "call_bash", ToolName: forkCLIBashToolName},
		{Type: result, ToolCallID: "other", ToolName: "other", Result: json.RawMessage(`{}`)},
		{Type: result, ToolCallID: "call_bash", ToolName: "advisor", ResultDelta: "a"},
		{Type: result, ToolCallID: "call_bash", ToolName: "acp_wait_agent", Result: json.RawMessage(`{}`)},
	}, got)
}

// TestForkCLIControlUserOnlyInterrupt interrupts a whole-call
// acp_wait_agent after its result is published and before the step
// commits, on the standalone and the stepped control route. The UI keeps
// the transcript under the inner name and the bash call ID, and the next
// prompt holds neither the transcript nor its reasoning.
func TestForkCLIControlUserOnlyInterrupt(t *testing.T) {
	t.Parallel()
	for _, stepped := range []bool{false, true} {
		t.Run(map[bool]string{false: "Standalone", true: "Stepped"}[stepped], func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			model := `{"response":"answer"}`
			user := json.RawMessage(`{"messages":[{"role":"assistant","content":[{"type":"reasoning","text":"private reasoning"}]}]}`)
			delta := `{"part":{"type":"reasoning","text":"private reasoning"}}` + "\n"
			c := newForkCLIControlFixture(t, nil, "acp_wait_agent")
			c.setRun("acp_wait_agent", func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
				chatloop.MessagePartPublisherFromContext(ctx)(codersdk.ChatMessageRoleTool, codersdk.ChatMessagePart{
					Type:        codersdk.ChatMessagePartTypeToolResult,
					ToolCallID:  call.ID,
					ToolName:    "acp_wait_agent",
					ResultDelta: delta,
				})
				return chattool.WithUserResult(fantasy.NewTextResponse(model), user), nil
			})

			clock := quartz.NewMock(t)
			buffer := messagepartbuffer.New(messagepartbuffer.Options{Clock: clock})
			t.Cleanup(buffer.Close)
			key := messagepartbuffer.Key{ChatID: c.f.chat.ID, HistoryVersion: 1, GenerationAttempt: 1}
			require.NoError(t, buffer.CreateEpisode(key))
			call := c.call(t, `coder tool acp_wait_agent --json '{}'`)
			require.NoError(t, buffer.AddPart(key, codersdk.ChatMessageRoleAssistant, codersdk.ChatMessageToolCall(call.Call.ToolCallID, call.Call.ToolName, json.RawMessage(call.Call.Input))))
			call.StepResult = stepped
			call.Publish = func(role codersdk.ChatMessageRole, part codersdk.ChatMessagePart) {
				require.NoError(t, buffer.AddPart(key, role, part))
			}
			out := c.d.control(ctx, call)
			require.NoError(t, out.Err)
			require.Equal(t, forkclitool.CallCompleted, out.Result.Status)

			// Interrupt after the result is published but before the step commits.
			require.NoError(t, buffer.CloseEpisode(key))
			parts, err := buffer.GetParts(key)
			require.NoError(t, err)
			require.Len(t, parts, 3)
			live := parts[1].MessagePart
			require.Equal(t, "call_bash", live.ToolCallID)
			require.Equal(t, "acp_wait_agent", live.ToolName, "the card reads the live transcript")
			require.Equal(t, delta, live.ResultDelta)
			final := parts[2].MessagePart
			require.Equal(t, "call_bash", final.ToolCallID)
			require.Equal(t, "acp_wait_agent", final.ToolName)
			require.JSONEq(t, string(user), string(final.Result))

			partial, err := bufferedPartsToPartialMessages(bufferedPartsToPartialMessagesInput{
				parts:          parts,
				contentVersion: chatprompt.CurrentContentVersion,
				logger:         testutil.Logger(t),
				interruptedAt:  clock.Now(),
			})
			require.NoError(t, err)
			require.Len(t, partial, 3)
			require.Equal(t, database.ChatMessageVisibilityUser, partial[1].Visibility)
			userPart := parseMessageParts(t, partial[1].Role, partial[1].Content)[0]
			require.Equal(t, "call_bash", userPart.ToolCallID)
			require.Equal(t, "acp_wait_agent", userPart.ToolName)
			require.JSONEq(t, string(user), string(userPart.Result))
			require.Equal(t, database.ChatMessageVisibilityModel, partial[2].Visibility)
			modelPart := parseMessageParts(t, partial[2].Role, partial[2].Content)[0]
			require.Equal(t, "call_bash", modelPart.ToolCallID)
			require.True(t, modelPart.IsError)
			require.JSONEq(t, `{"error":"tool call was interrupted"}`, string(modelPart.Result))

			rows := make([]database.ChatMessage, 0, len(partial))
			for _, message := range partial {
				rows = append(rows, database.ChatMessage{Role: message.Role, Content: message.Content, Visibility: message.Visibility, ContentVersion: message.ContentVersion})
			}
			prompt, err := chatprompt.ConvertMessagesWithFiles(ctx, rows, nil, testutil.Logger(t), nil, uuid.NullUUID{})
			require.NoError(t, err)
			encoded, err := json.Marshal(prompt)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), "private reasoning")
			require.Contains(t, string(encoded), "tool call was interrupted")
		})
	}
}

// setRun gives the test tool name of c the run function run.
func (c forkCLIControlFixture) setRun(name string, run func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error)) {
	for i, tool := range c.d.Env.Tools {
		if fake, ok := tool.(forkCLIFakeTool); ok && fake.name == name {
			fake.run = run
			c.d.Env.Tools[i] = fake
			return
		}
	}
	panic("no test tool " + name)
}

// forkCLIRowAssociations decodes what the journal recorded on row.
func forkCLIRowAssociations(t *testing.T, row forkdb.ChatNestedCall) []forkclitool.Association {
	t.Helper()
	var out []forkclitool.Association
	if len(row.Associations) > 0 {
		require.NoError(t, json.Unmarshal(row.Associations, &out))
	}
	return out
}

// TestForkCLIControlRerun covers the association a control call records
// and a call an earlier worker lost. A replay safe call runs again under
// the same tool call ID, with its hooks, even after the first run recorded
// what it created. A call that is not replay safe and recorded something
// ends uncertain and does not run.
func TestForkCLIControlRerun(t *testing.T) {
	t.Parallel()
	command := `coder tool spawn_agent --json '{}'`
	child := forkclitool.Association{Kind: forkCLIAssociationChat, ID: uuid.NewString()}
	inv := func(c forkCLIControlFixture) forkCLIInvocation {
		return forkCLIInvocation{RequestID: c.requestID(), ToolID: "builtin:" + spawnAgentToolName, Input: []byte(`{}`)}
	}
	setup := func(t *testing.T) (forkCLIControlFixture, *sync.Mutex, *[]string) {
		t.Helper()
		c := newForkCLIControlFixture(t, nil, spawnAgentToolName)
		var (
			mu  sync.Mutex
			ids []string
		)
		c.setRun(spawnAgentToolName, func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			mu.Lock()
			ids = append(ids, call.ID)
			mu.Unlock()
			forkCLIAssociate(ctx, child.Kind, child.ID)
			return fantasy.NewTextResponse("spawned " + child.ID), nil
		})
		return c, &mu, &ids
	}
	// lose claims the call as an earlier worker that recorded the child and
	// then lost the lease would.
	lose := func(ctx context.Context, t *testing.T, c forkCLIControlFixture, replaySafe bool) {
		t.Helper()
		scope := c.f.bound(t)
		scope.replaySafe = replaySafe
		start := scope.start(inv(c))
		claimed, err := scope.journal.Begin(ctx, start)
		require.NoError(t, err)
		require.NoError(t, scope.journal.Associate(ctx, start.Key, claimed.Fence, child))
		c.f.clock.Advance(forkCLIJournalLease + time.Second).MustWait(ctx)
	}
	always := func(forkCLICatalogEntry) bool { return true }

	t.Run("FirstRun", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c, mu, ids := setup(t)
		call := c.call(t, command)
		call.ReplaySafe = always
		out := c.d.control(ctx, call)
		require.NoError(t, out.Err)
		require.True(t, out.claimed)
		require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
		mu.Lock()
		require.Equal(t, []string{c.requestID().String()}, *ids)
		mu.Unlock()
		row, ok := c.f.row(ctx, t, c.requestID())
		require.True(t, ok)
		require.True(t, row.ReplaySafe)
		require.Equal(t, string(forkclitool.EventCompleted), row.State)
		require.Equal(t, []forkclitool.Association{child}, forkCLIRowAssociations(t, row))
	})

	t.Run("ReplaySafe", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c, mu, ids := setup(t)
		lose(ctx, t, c, true)
		call := c.call(t, command)
		call.ReplaySafe = always
		out := c.d.control(ctx, call)
		require.NoError(t, out.Err)
		require.True(t, out.claimed)
		require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
		require.Equal(t, c.requestID(), out.Result.RequestID)
		mu.Lock()
		require.Equal(t, []string{c.requestID().String()}, *ids, "the rerun keeps the tool call ID")
		mu.Unlock()
		require.Len(t, c.consumer.recorded(), 2, "the rerun runs the hooks again")
		row, ok := c.f.row(ctx, t, c.requestID())
		require.True(t, ok)
		require.Equal(t, string(forkclitool.EventCompleted), row.State)
		require.Equal(t, []forkclitool.Association{child}, forkCLIRowAssociations(t, row), "the rerun records the child once")
	})

	t.Run("NotReplaySafe", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c, mu, ids := setup(t)
		lose(ctx, t, c, false)
		out := c.d.control(ctx, c.call(t, command))
		requireForkCLIError(t, out, forkclitool.CallUncertain, forkclitool.ErrorUncertain)
		require.False(t, out.claimed)
		mu.Lock()
		require.Empty(t, *ids)
		mu.Unlock()
		require.Empty(t, c.consumer.recorded())
		row, ok := c.f.row(ctx, t, c.requestID())
		require.True(t, ok)
		require.Equal(t, string(forkclitool.EventUncertain), row.State)
	})
}

// TestForkCLIAssociateOutsideCall checks that a tool outside a claimed
// call, as in a model step, records nothing and does not panic.
func TestForkCLIAssociateOutsideCall(t *testing.T) {
	t.Parallel()
	forkCLIAssociate(context.Background(), forkCLIAssociationChat, uuid.NewString())
}

// TestForkCLIReplaySafe follows the declaration of each built-in tool, and
// keeps spawn_agent and message_agent uncertain unless their replay safe
// wrapper applies.
func TestForkCLIReplaySafe(t *testing.T) {
	t.Parallel()
	off := &Server{}
	nested := &Server{experiments: codersdk.Experiments{codersdk.ExperimentForkNestedSubagents}}
	task := &Server{experiments: codersdk.Experiments{codersdk.ExperimentForkTaskTool}}
	computerUse := database.Chat{Mode: database.NullChatMode{ChatMode: database.ChatModeComputerUse, Valid: true}}
	builtin := func(name string) forkCLICatalogEntry {
		return forkCLICatalogEntry{Name: name, Source: forkCLISourceBuiltin}
	}
	cases := []struct {
		name   string
		server *Server
		chat   database.Chat
		entry  forkCLICatalogEntry
		want   bool
	}{
		{name: "ReadOnly", server: off, entry: builtin("read_file"), want: true},
		{name: "Idempotent", server: off, entry: builtin("create_workspace"), want: true},
		{name: "CallID", server: off, entry: builtin("write_file"), want: true},
		{name: "AttachFile", server: off, entry: builtin("attach_file"), want: true},
		{name: "AtLeastOnce", server: off, entry: builtin("process_signal")},
		{name: "NotDeclared", server: off, entry: builtin("not_declared")},
		{name: "MCP", server: off, entry: forkCLICatalogEntry{Name: "read_file", Source: forkCLISourceMCP}},
		{name: "SpawnWithoutWrapper", server: off, entry: builtin(spawnAgentToolName)},
		{name: "MessageWithoutWrapper", server: off, entry: builtin(messageAgentToolName)},
		{name: "SpawnNested", server: nested, entry: builtin(spawnAgentToolName), want: true},
		{name: "MessageNested", server: nested, entry: builtin(messageAgentToolName), want: true},
		{name: "SpawnTask", server: task, entry: builtin(spawnAgentToolName), want: true},
		{name: "SpawnTaskCannotSpawn", server: task, chat: computerUse, entry: builtin(spawnAgentToolName)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, tc.server.forkCLIReplaySafe(tc.chat)(tc.entry))
		})
	}
}
