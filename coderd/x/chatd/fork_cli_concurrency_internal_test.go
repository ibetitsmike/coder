package chatd

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// These tests cover the script calls of one turn that overlap in time: the
// order each call sees and the runtime each call is billed for. Every wait is
// on a gate, a result or the coordinator's state, and time moves only when
// the test advances the mock clock, so each billed interval is exact.

// forkCLIConcurrencyRuns holds each run of its tools at the gate its input
// names, and records the prior results of its order key that the run saw.
type forkCLIConcurrencyRuns struct {
	gates map[string]*forkCLIGate
	prior chan []string
}

func newForkCLIConcurrencyRuns(t *testing.T, steps ...string) *forkCLIConcurrencyRuns {
	t.Helper()
	// The room for a second run of each step lets a wrong run end, so the
	// test fails on its assertions.
	r := &forkCLIConcurrencyRuns{gates: make(map[string]*forkCLIGate), prior: make(chan []string, 4*len(steps))}
	for _, step := range steps {
		r.gates[step] = newForkCLIGate(t)
	}
	return r
}

func (r *forkCLIConcurrencyRuns) tool(name string) forkCLIFakeTool {
	tool := newForkCLITestTool(name)
	tool.run = func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
		var args struct {
			Step string `json:"step"`
		}
		if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
			return fantasy.ToolResponse{}, err
		}
		var prior []string
		for _, result := range chatloop.PriorOrderedToolResults(ctx) {
			prior = append(prior, result.ToolCallID)
		}
		r.prior <- prior
		if err := r.gates[args.Step].wait(ctx); err != nil {
			return fantasy.ToolResponse{}, err
		}
		return fantasy.NewTextResponse("ran " + args.Step), nil
	}
	return tool
}

// requireHeld requires that the run of step has not started.
func (r *forkCLIConcurrencyRuns) requireHeld(t *testing.T, step string) {
	t.Helper()
	select {
	case <-r.gates[step].started:
		t.Fatalf("%s started before the call it follows ended", step)
	default:
	}
}

// forkCLIConcurrencyScript returns the coordinator of one bash call of the
// turn: its own scope, grant and journal key over the tools of d.
func forkCLIConcurrencyScript(t *testing.T, f forkCLIJournalFixture, d *forkCLIDispatcher, callID string, maxCalls int) *forkCLICoordinator {
	t.Helper()
	script := *d
	script.Clock = f.clock
	scope := f.scope(t)
	scope.Key.ProviderCallID = callID
	scope.ProcessID = "proc-" + callID
	c, err := newForkCLIJournaledCoordinator(testutil.Context(t, testutil.WaitLong), &script, f.grant(t, &script, scope), maxCalls, scope)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

// requireForkCLIConcurrencyRan requires a completed call billed from start to
// end.
func requireForkCLIConcurrencyRan(t *testing.T, outcome forkCLIOutcome, start, end time.Time) {
	t.Helper()
	require.NoError(t, outcome.Err)
	require.Equal(t, forkclitool.CallCompleted, outcome.Result.Status, outcome.Result.Error)
	require.NotNil(t, outcome.Billed)
	require.WithinDuration(t, start, outcome.Billed.Start, 0)
	require.WithinDuration(t, end, outcome.Billed.End, 0)
}

// TestForkCLIConcurrencyTwoScripts runs the scripts of two bash calls of one
// assistant message at once. Each script keeps its own order and does not
// wait for the other. The turn's runtime counts the overlap once.
func TestForkCLIConcurrencyTwoScripts(t *testing.T) {
	t.Parallel()

	// combined is the billed runtime of both scripts on the one turn.
	combined := func(a, b forkCLIScopeUsage) forkCLIScopeUsage {
		return forkCLIScopeUsage{Billed: slices.Concat(a.Billed, b.Billed)}
	}
	requireRow := func(ctx context.Context, t *testing.T, f forkCLIJournalFixture, inv forkCLIInvocation, callID string) {
		t.Helper()
		row, ok := f.row(ctx, t, inv.RequestID)
		require.True(t, ok)
		require.Equal(t, callID, row.ProviderCallID)
		require.Equal(t, string(forkclitool.EventCompleted), row.State)
	}

	t.Run("SameChild", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		runs := newForkCLIConcurrencyRuns(t, "a1", "a2", "b1")
		keyed := forkOrderedTool{AgentTool: runs.tool("read_template"), orderKey: forkSubagentOrderKey}
		d := newForkCLITestDispatcher(t, nil, keyed)
		a := forkCLIConcurrencyScript(t, f, d, "call_bash_a", 4)
		b := forkCLIConcurrencyScript(t, f, d, "call_bash_b", 4)
		child := uuid.New()
		call := func(step string) forkCLIInvocation {
			return forkCLITestCall("read_template", fmt.Sprintf(`{"chat_id":%q,"step":%q}`, child, step))
		}
		key := forkSubagentOrderKey(forkCLISubagentInput(child))
		start := f.clock.Now()
		at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }

		a1, a2, b1 := call("a1"), call("a2"), call("b1")
		a1Done := goForkCLICall(ctx, a, a1)
		runs.gates["a1"].requireStarted(ctx, t)
		first := forkCLIKeyTail(key)(a)
		a2Done := goForkCLICall(ctx, a, a2)
		requireForkCLIState(t, a, func(c *forkCLICoordinator) bool { return c.keyTail[key] != first })

		// The other script's call on the same child starts and ends while
		// both calls of the first script wait.
		f.clock.Advance(2 * time.Second).MustWait(ctx)
		b1Done := goForkCLICall(ctx, b, b1)
		runs.gates["b1"].requireStarted(ctx, t)
		f.clock.Advance(3 * time.Second).MustWait(ctx)
		runs.gates["b1"].open()
		requireForkCLIConcurrencyRan(t, testutil.RequireReceive(ctx, t, b1Done), at(2), at(5))
		runs.requireHeld(t, "a2")

		f.clock.Advance(time.Second).MustWait(ctx)
		runs.gates["a1"].open()
		requireForkCLIConcurrencyRan(t, testutil.RequireReceive(ctx, t, a1Done), at(0), at(6))
		runs.gates["a2"].requireStarted(ctx, t)
		f.clock.Advance(2 * time.Second).MustWait(ctx)
		runs.gates["a2"].open()
		// The time a2 waited for a1 is not billed.
		requireForkCLIConcurrencyRan(t, testutil.RequireReceive(ctx, t, a2Done), at(6), at(8))

		// The runs started in the order a1, b1, a2. Only a2 follows a call of
		// its own script, and it sees that call's result alone.
		require.Empty(t, <-runs.prior)
		require.Empty(t, <-runs.prior)
		require.Equal(t, []string{a1.RequestID.String()}, <-runs.prior)

		requireRow(ctx, t, f, a1, "call_bash_a")
		requireRow(ctx, t, f, a2, "call_bash_a")
		requireRow(ctx, t, f, b1, "call_bash_b")

		usageA, usageB := a.Close(), b.Close()
		require.Len(t, usageA.Billed, 2)
		require.Len(t, usageB.Billed, 1)
		require.Equal(t, 8*time.Second, usageA.Runtime())
		require.Equal(t, 3*time.Second, usageB.Runtime())
		turn := combined(usageA, usageB)
		require.Equal(t, 8*time.Second, turn.Runtime(), "the overlap of the two scripts is billed once")
		// Both scripts ran past the shell's four seconds, and one of those
		// seconds is shared, so the parts add to five and the turn owes four.
		outer := chatloop.BilledInterval{Start: at(0), End: at(4)}
		require.Equal(t, 4*time.Second, usageA.Uncovered(outer))
		require.Equal(t, time.Second, usageB.Uncovered(outer))
		require.Equal(t, 4*time.Second, turn.Uncovered(outer))
	})

	t.Run("Serial", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		runs := newForkCLIConcurrencyRuns(t, "a1", "a2", "b1")
		shared := runs.tool("read_template")
		serial := forkCLISerialTestTool{runs.tool("todo_write")}
		d := newForkCLITestDispatcher(t, nil, shared, serial)
		a := forkCLIConcurrencyScript(t, f, d, "call_bash_a", 4)
		b := forkCLIConcurrencyScript(t, f, d, "call_bash_b", 4)
		start := f.clock.Now()
		at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }

		a1Done := goForkCLICall(ctx, a, forkCLITestCall("read_template", `{"step":"a1"}`))
		runs.gates["a1"].requireStarted(ctx, t)
		a2Done := goForkCLICall(ctx, a, forkCLITestCall("todo_write", `{"step":"a2"}`))
		requireForkCLIState(t, a, func(c *forkCLICoordinator) bool { return c.barrier != nil })

		// A serial call is exclusive within its script only: the other
		// script's serial call runs beside the first script's calls.
		f.clock.Advance(time.Second).MustWait(ctx)
		b1Done := goForkCLICall(ctx, b, forkCLITestCall("todo_write", `{"step":"b1"}`))
		runs.gates["b1"].requireStarted(ctx, t)
		f.clock.Advance(time.Second).MustWait(ctx)
		runs.gates["b1"].open()
		requireForkCLIConcurrencyRan(t, testutil.RequireReceive(ctx, t, b1Done), at(1), at(2))
		runs.requireHeld(t, "a2")

		f.clock.Advance(time.Second).MustWait(ctx)
		runs.gates["a1"].open()
		requireForkCLIConcurrencyRan(t, testutil.RequireReceive(ctx, t, a1Done), at(0), at(3))
		runs.gates["a2"].requireStarted(ctx, t)
		f.clock.Advance(time.Second).MustWait(ctx)
		runs.gates["a2"].open()
		requireForkCLIConcurrencyRan(t, testutil.RequireReceive(ctx, t, a2Done), at(3), at(4))

		turn := combined(a.Close(), b.Close())
		require.Len(t, turn.Billed, 3)
		require.Equal(t, 4*time.Second, turn.Runtime(), "the overlap of the two scripts is billed once")
	})
}

// TestForkCLIConcurrencyOverlapUsage bills the calls of one script that
// overlap, with a serial call queued behind them. The usage is the union of
// the runs, and the time the serial call waited is not a run.
func TestForkCLIConcurrencyOverlapUsage(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	runs := newForkCLIConcurrencyRuns(t, "first", "second", "serial")
	shared := runs.tool("read_template")
	serial := forkCLISerialTestTool{runs.tool("todo_write")}
	c := forkCLIConcurrencyScript(t, f, newForkCLITestDispatcher(t, nil, shared, serial), "call_bash", 4)
	start := f.clock.Now()
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }

	firstDone := goForkCLICall(ctx, c, forkCLITestCall("read_template", `{"step":"first"}`))
	runs.gates["first"].requireStarted(ctx, t)
	f.clock.Advance(2 * time.Second).MustWait(ctx)
	secondDone := goForkCLICall(ctx, c, forkCLITestCall("read_template", `{"step":"second"}`))
	runs.gates["second"].requireStarted(ctx, t)
	f.clock.Advance(time.Second).MustWait(ctx)
	serialDone := goForkCLICall(ctx, c, forkCLITestCall("todo_write", `{"step":"serial"}`))
	requireForkCLIState(t, c, func(c *forkCLICoordinator) bool { return c.barrier != nil })

	f.clock.Advance(time.Second).MustWait(ctx)
	runs.gates["first"].open()
	requireForkCLIConcurrencyRan(t, testutil.RequireReceive(ctx, t, firstDone), at(0), at(4))
	runs.requireHeld(t, "serial")
	f.clock.Advance(2 * time.Second).MustWait(ctx)
	runs.gates["second"].open()
	requireForkCLIConcurrencyRan(t, testutil.RequireReceive(ctx, t, secondDone), at(2), at(6))
	runs.gates["serial"].requireStarted(ctx, t)
	f.clock.Advance(2 * time.Second).MustWait(ctx)
	runs.gates["serial"].open()
	requireForkCLIConcurrencyRan(t, testutil.RequireReceive(ctx, t, serialDone), at(6), at(8))

	usage := c.Close()
	require.Len(t, usage.Billed, 3)
	require.Equal(t, 8*time.Second, usage.Runtime(), "the overlap from two to four seconds counts once")
	require.Zero(t, usage.Uncovered(chatloop.BilledInterval{Start: at(0), End: at(8)}), "the shell call already covers every run")
	require.Equal(t, 3*time.Second, usage.Uncovered(chatloop.BilledInterval{Start: at(0), End: at(5)}))
	require.Equal(t, 5*time.Second, usage.Uncovered(chatloop.BilledInterval{Start: at(3), End: at(6)}))
}

// TestForkCLIConcurrencyJournaledBilling sends each of several calls again
// while it runs and after it ended, on the worker that runs it and on another
// one. Only the run that claimed the call is billed. The coordinator keeps
// the billing record of its calls: dispatch takes no recorder from outside.
func TestForkCLIConcurrencyJournaledBilling(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	const calls = 4
	steps := make([]string, 0, calls)
	invs := make([]forkCLIInvocation, 0, calls)
	for i := range calls {
		step := fmt.Sprintf("call%d", i)
		steps = append(steps, step)
		invs = append(invs, forkCLITestCall("read_template", fmt.Sprintf(`{"step":%q}`, step)))
	}
	runs := newForkCLIConcurrencyRuns(t, steps...)
	tool := runs.tool("read_template")
	hooks, consumer := newForkCLIHookTrigger(t, nil)
	d := newForkCLITestDispatcher(t, hooks, tool)
	// The limit leaves room for the retries, so a busy retry is one the
	// journal refused and not one over the limit.
	worker := forkCLIConcurrencyScript(t, f, d, "call_bash", 4*calls)
	other := forkCLIConcurrencyScript(t, f, d, "call_bash", 4*calls)
	start := f.clock.Now()

	// retryAll sends every call to both workers at the same time and returns
	// the outcomes by call.
	retryAll := func() [][]forkCLIOutcome {
		pending := make([][]<-chan forkCLIOutcome, calls)
		for i, inv := range invs {
			pending[i] = []<-chan forkCLIOutcome{goForkCLICall(ctx, worker, inv), goForkCLICall(ctx, other, inv)}
		}
		out := make([][]forkCLIOutcome, calls)
		for i := range pending {
			for _, done := range pending[i] {
				out[i] = append(out[i], testutil.RequireReceive(ctx, t, done))
			}
		}
		return out
	}

	running := make([]<-chan forkCLIOutcome, 0, calls)
	for _, inv := range invs {
		running = append(running, goForkCLICall(ctx, worker, inv))
	}
	for _, step := range steps {
		runs.gates[step].requireStarted(ctx, t)
	}
	for _, outcomes := range retryAll() {
		for _, outcome := range outcomes {
			requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorBusy)
			require.Nil(t, outcome.Billed)
			require.False(t, outcome.claimed)
		}
	}

	f.clock.Advance(3 * time.Second).MustWait(ctx)
	for _, step := range steps {
		runs.gates[step].open()
	}
	first := make([]forkCLIOutcome, 0, calls)
	for _, done := range running {
		outcome := testutil.RequireReceive(ctx, t, done)
		requireForkCLIConcurrencyRan(t, outcome, start, start.Add(3*time.Second))
		first = append(first, outcome)
	}

	f.clock.Advance(5 * time.Second).MustWait(ctx)
	for i, outcomes := range retryAll() {
		for _, outcome := range outcomes {
			require.NoError(t, outcome.Err)
			require.Equal(t, first[i].Result, outcome.Result)
			require.Nil(t, outcome.Billed, "a replay is not billed")
			require.Empty(t, outcome.HookResults)
		}
	}

	require.Len(t, tool.calls(), calls, "each call ran once")
	seen := make(map[string][]agenthooks.EventType)
	for _, event := range consumer.recorded() {
		seen[event.ToolUseID] = append(seen[event.ToolUseID], event.Type)
	}
	require.Len(t, seen, calls)
	for _, inv := range invs {
		require.Equal(t, []agenthooks.EventType{agenthooks.EventPreToolUse, agenthooks.EventPostToolUse}, seen[inv.RequestID.String()])
	}
	usage := worker.Close()
	require.Len(t, usage.Billed, calls, "each call is billed once")
	require.Equal(t, 3*time.Second, usage.Runtime())
	require.Empty(t, other.Close().Billed, "the worker that only replayed bills nothing")
}

// TestForkCLIConcurrencyControlBilledOnce gives every attempt of one server
// control action the step's billing recorder. An attempt that finds the call
// running and one that replays its record leave no mark on it.
func TestForkCLIConcurrencyControlBilledOnce(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	c := newForkCLIControlFixture(t, nil)
	c.d.Clock = c.f.clock
	gate := newForkCLIGate(t)
	const name = "create_workspace"
	held := c.tool(name)
	held.run = func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		if err := gate.wait(ctx); err != nil {
			return fantasy.ToolResponse{}, err
		}
		return fantasy.NewTextResponse("created"), nil
	}
	index := slices.IndexFunc(c.d.Env.Tools, func(tool fantasy.AgentTool) bool { return tool.Info().Name == name })
	require.GreaterOrEqual(t, index, 0)
	c.d.Env.Tools[index] = held

	billing := &forkCLITestBilling{}
	recorded := func() (starts, ends []int) {
		billing.mu.Lock()
		defer billing.mu.Unlock()
		return slices.Clone(billing.starts), slices.Clone(billing.ends)
	}
	// Each attempt journals as another worker, as after a crash.
	attempt := func() forkCLIControlCall {
		call := c.call(t, `coder tool create_workspace --json '{}'`)
		call.Billing, call.BillingIndex = billing, 3
		return call
	}
	start := c.f.clock.Now()

	firstDone := make(chan forkCLIOutcome, 1)
	running := attempt()
	go func() { firstDone <- c.d.control(ctx, running) }()
	gate.requireStarted(ctx, t)

	busy := c.d.control(ctx, attempt())
	requireForkCLIError(t, busy, forkclitool.CallError, forkclitool.ErrorBusy)
	require.Nil(t, busy.Billed)
	starts, ends := recorded()
	require.Equal(t, []int{3}, starts, "the busy attempt records no start")
	require.Empty(t, ends)

	c.f.clock.Advance(2 * time.Second).MustWait(ctx)
	gate.open()
	first := testutil.RequireReceive(ctx, t, firstDone)
	requireForkCLIConcurrencyRan(t, first, start, start.Add(2*time.Second))

	c.f.clock.Advance(5 * time.Second).MustWait(ctx)
	replay := c.d.control(ctx, attempt())
	require.NoError(t, replay.Err)
	require.False(t, replay.claimed)
	require.Equal(t, first.Result, replay.Result)
	require.Nil(t, replay.Billed, "a replay is not billed")

	starts, ends = recorded()
	require.Equal(t, []int{3}, starts, "the call is billed once")
	require.Equal(t, []int{3}, ends)
	require.Len(t, held.calls(), 1)
	require.Len(t, c.consumer.recorded(), 2, "the hooks ran once")
}
