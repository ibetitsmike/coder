package chatd

import (
	"testing"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIDynamicCase names a caller-supplied tool in a script call. A tool the
// client runs has no server handler, so no spelling of its ID may reach one.
type forkCLIDynamicCase struct {
	name string
	id   string
	code forkclitool.ErrorCode
	// twoHandlers offers a builtin and a client tool of the shared name, as
	// a turn that failed to drop one of them would. Otherwise one tool
	// carries the name and both name sets list it.
	twoHandlers bool
	// policy is whether the ID binds to one tool, which policy then
	// refuses. The journal records such a refusal as a denial.
	policy bool
}

// forkCLIDynamicCases use client_tool, a client tool, and todo_read, a name
// that is both a builtin and a client tool. The dispatcher does not prefer the
// builtin: the shared name belongs to the client source, so the builtin ID
// binds to nothing.
var forkCLIDynamicCases = []forkCLIDynamicCase{
	{name: "DynamicID", id: "dynamic:client_tool", code: forkclitool.ErrorUnavailable, policy: true},
	{name: "BuiltinID", id: "builtin:client_tool", code: forkclitool.ErrorUnknownTool},
	{name: "SharedNameBuiltinID", id: "builtin:todo_read", code: forkclitool.ErrorUnknownTool},
	{name: "SharedNameDynamicID", id: "dynamic:todo_read", code: forkclitool.ErrorUnavailable, policy: true},
	{name: "TwoHandlersBuiltinID", id: "builtin:todo_read", code: forkclitool.ErrorUnknownTool, twoHandlers: true},
	{name: "TwoHandlersDynamicID", id: "dynamic:todo_read", code: forkclitool.ErrorUnavailable, twoHandlers: true},
}

type forkCLIDynamicFixture struct {
	d *forkCLIDispatcher
	// refused are the handlers no case may run.
	refused []forkCLIFakeTool
	// control is a builtin every path runs.
	control  forkCLIFakeTool
	consumer *forkCLIHookConsumer
}

// newForkCLIDynamicFixture returns a dispatcher whose classifier allows every
// tool, so each refusal holds against a classifier that would elevate any.
func newForkCLIDynamicFixture(t *testing.T, tc forkCLIDynamicCase) forkCLIDynamicFixture {
	t.Helper()
	hooks, consumer := newForkCLIHookTrigger(t, nil)
	control, client, shared := newForkCLITestTool("process_list"), newForkCLITestTool("client_tool"), newForkCLITestTool("todo_read")
	f := forkCLIDynamicFixture{
		d:        newForkCLITestDispatcher(t, hooks, control, client, shared),
		refused:  []forkCLIFakeTool{client, shared},
		control:  control,
		consumer: consumer,
	}
	if tc.twoHandlers {
		second := newForkCLITestTool("todo_read")
		f.d.Env.Tools = append(f.d.Env.Tools, second)
		f.refused = append(f.refused, second)
	}
	delete(f.d.Env.BuiltinToolNames, "client_tool")
	f.d.Env.DynamicToolNames = map[string]bool{"client_tool": true, "todo_read": true}
	return f
}

// requireRefused checks that only the control call that followed the refused
// one ran a handler and hooks. The control call proves that the path was open
// and that the refusal came from the tool alone.
func (f forkCLIDynamicFixture) requireRefused(t *testing.T, controlID uuid.UUID) {
	t.Helper()
	requireForkCLINoneRan(t, f.refused)
	require.Len(t, f.control.calls(), 1)
	events := f.consumer.recorded()
	require.Len(t, events, 2)
	for i, want := range []agenthooks.EventType{agenthooks.EventPreToolUse, agenthooks.EventPostToolUse} {
		require.Equal(t, want, events[i].Type)
		require.Equal(t, controlID.String(), events[i].ToolUseID)
	}
}

func TestForkCLIDynamicDispatch(t *testing.T) {
	t.Parallel()
	for _, tc := range forkCLIDynamicCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			f := newForkCLIDynamicFixture(t, tc)
			grant := forkCLITestGrant(t, f.d)

			out := f.d.Dispatch(ctx, grant, forkCLITestCallID(tc.id, `{}`))
			requireForkCLIError(t, out, forkclitool.CallError, tc.code)
			require.NoError(t, out.Err)
			require.Nil(t, out.Billed)

			control := forkCLITestCall("process_list", `{}`)
			require.Equal(t, forkclitool.CallCompleted, f.d.Dispatch(ctx, grant, control).Result.Status)
			f.requireRefused(t, control.RequestID)
		})
	}
}

func TestForkCLIDynamicJournaled(t *testing.T) {
	t.Parallel()
	journal := newForkCLIJournalFixture(t)
	for _, tc := range forkCLIDynamicCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			f := newForkCLIDynamicFixture(t, tc)
			c := journal.coordinator(t, f.d, journal.scope(t))
			inv := forkCLITestCallID(tc.id, `{}`)
			status := forkclitool.CallError
			if tc.policy {
				status = forkclitool.CallDenied
			}

			// A retry of the request ID is refused the same way.
			for range 2 {
				out := c.Call(ctx, inv)
				requireForkCLIError(t, out, status, tc.code)
				require.NoError(t, out.Err)
				require.False(t, out.claimed)
			}
			row, ok := journal.row(ctx, t, inv.RequestID)
			require.Equal(t, tc.policy, ok, "only a policy refusal is recorded")
			if ok {
				require.Equal(t, string(forkclitool.EventDenied), row.State)
			}

			control := forkCLITestCall("process_list", `{}`)
			require.Equal(t, forkclitool.CallCompleted, c.Call(ctx, control).Result.Status)
			require.NoError(t, c.Err())
			require.Len(t, c.Close().Billed, 1)
			f.requireRefused(t, control.RequestID)
		})
	}
}

func TestForkCLIDynamicBridge(t *testing.T) {
	t.Parallel()
	for _, tc := range forkCLIDynamicCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			f := newForkCLIDynamicFixture(t, tc)
			b, peer := newForkCLIBridgeHarness(t, f.d).startBridged(ctx, t)

			req := forkCLIBridgeCallRequest(uuid.New(), "", `{}`)
			req.ToolID = tc.id
			called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 1, forkclitool.MethodCall, req))
			requireForkCLIError(t, forkCLIOutcome{Result: called}, forkclitool.CallError, tc.code)

			control := forkCLIBridgeCallRequest(uuid.New(), "process_list", `{}`)
			ran := forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 2, forkclitool.MethodCall, control))
			require.Equal(t, forkclitool.CallCompleted, ran.Status)
			report := b.Close()
			require.NoError(t, report.Err)
			require.Len(t, report.HookResults, 2)
			require.Len(t, report.Usage.Billed, 1)
			f.requireRefused(t, control.RequestID)
		})
	}
}

// TestForkCLIDynamicTurn uses the tools of a real turn whose chat declares a
// client tool named read_file. The turn deliberately prefers the builtin and
// drops the client tool of that name, so the builtin ID runs the builtin. The
// other IDs reach no handler.
func TestForkCLIDynamicTurn(t *testing.T) {
	t.Parallel()
	b := newForkCLIParityBase(t)
	chat := b.rootChat(t, database.NullChatPlanMode{})
	chat.DynamicTools = pqtype.NullRawMessage{RawMessage: []byte(`[{"name":"read_file"},{"name":"client_tool"}]`), Valid: true}
	p := newForkCLIParity(t, b.server, b.db, chat, b.conn, nil)
	p.cli.Classify = func(forkCLIToolIdentity) forkCLIAuthority { return forkCLIAuthorityScript }
	require.Equal(t, map[string]bool{"client_tool": true}, p.env.DynamicToolNames)
	require.Contains(t, toolNames(p.env.Tools), "client_tool")
	const input = `{"path":"/home/coder/a.txt"}`

	for id, code := range map[string]forkclitool.ErrorCode{
		"dynamic:client_tool": forkclitool.ErrorUnavailable,
		"builtin:client_tool": forkclitool.ErrorUnknownTool,
		"dynamic:read_file":   forkclitool.ErrorUnknownTool,
	} {
		out, _ := p.runCLI(t, id, input)
		requireForkCLIError(t, out, forkclitool.CallError, code)
		require.NoError(t, out.Err, id)
	}
	require.Empty(t, b.conn.recorded())
	require.Empty(t, p.hooks.recorded())

	out, _ := p.runCLI(t, "builtin:read_file", input)
	require.NoError(t, out.Err)
	require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
	require.Equal(t, []string{"read /home/coder/a.txt"}, b.conn.recorded())
	require.Len(t, p.hooks.recorded(), 2)
}
