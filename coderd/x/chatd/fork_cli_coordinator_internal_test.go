package chatd

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

type forkCLISerialTestTool struct{ forkCLITestTool }

func (forkCLISerialTestTool) SerialToolCalls() bool { return true }

const forkCLIHaltedText = "an earlier action failed, so this one did not run"

type forkCLIHaltingTestTool struct{ forkCLISerialTestTool }

func (forkCLIHaltingTestTool) HaltedToolCallError() (string, bool) { return forkCLIHaltedText, true }

// forkCLIGate holds a tool run until the test releases it.
type forkCLIGate struct {
	started  chan struct{}
	release  chan struct{}
	once     sync.Once
	released sync.Once
}

func newForkCLIGate(t *testing.T) *forkCLIGate {
	g := &forkCLIGate{started: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(g.open)
	return g
}

func (g *forkCLIGate) open() { g.released.Do(func() { close(g.release) }) }

func (g *forkCLIGate) wait(ctx context.Context) error {
	g.once.Do(func() { close(g.started) })
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *forkCLIGate) requireStarted(ctx context.Context, t *testing.T) {
	t.Helper()
	select {
	case <-g.started:
	case <-ctx.Done():
		t.Fatal("the tool did not start")
	}
}

type forkCLITestLog struct {
	mu     sync.Mutex
	events []string
}

func (l *forkCLITestLog) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *forkCLITestLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func newForkCLITestCoordinator(t *testing.T, d *forkCLIDispatcher, maxCalls int) *forkCLICoordinator {
	t.Helper()
	c := newForkCLICoordinator(testutil.Context(t, testutil.WaitLong), d, maxCalls)
	t.Cleanup(func() { c.Close() })
	return c
}

func goForkCLICall(ctx context.Context, c *forkCLICoordinator, inv forkCLIInvocation) <-chan forkCLIOutcome {
	done := make(chan forkCLIOutcome, 1)
	go func() { done <- c.Call(ctx, inv) }()
	return done
}

// requireForkCLIState waits until cond holds for the coordinator's state.
func requireForkCLIState(t *testing.T, c *forkCLICoordinator, cond func(*forkCLICoordinator) bool) {
	t.Helper()
	require.True(t, testutil.Eventually(testutil.Context(t, testutil.WaitShort), t, func(context.Context) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return cond(c)
	}, testutil.IntervalFast))
}

func forkCLIKeyTail(key string) func(*forkCLICoordinator) chan struct{} {
	return func(c *forkCLICoordinator) chan struct{} {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.keyTail[key]
	}
}

// newForkCLISubagentTools returns message_agent and wait_agent with the
// order keys of the chat loop. message_agent fails for blockedChat after the
// gate opens.
func newForkCLISubagentTools(gate *forkCLIGate, blockedChat uuid.UUID, fail bool) (message, wait forkCLITestTool, tools []fantasy.AgentTool) {
	message = newForkCLITestTool(messageAgentToolName)
	message.run = func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
		if strings.Contains(call.Input, blockedChat.String()) {
			if err := gate.wait(ctx); err != nil {
				return fantasy.ToolResponse{}, err
			}
			if fail {
				return fantasy.NewTextErrorResponse("the child is gone"), nil
			}
		}
		return fantasy.NewTextResponse("sent"), nil
	}
	wait = newForkCLITestTool("wait_agent")
	tools = []fantasy.AgentTool{
		forkOrderedTool{AgentTool: message, orderKey: forkSubagentOrderKey},
		forkOrderedWaitAgentTool{forkOrderedTool: forkOrderedTool{AgentTool: wait, orderKey: forkSubagentOrderKey}},
	}
	return message, wait, tools
}

func forkCLISubagentInput(chatID uuid.UUID) string {
	return `{"chat_id":"` + chatID.String() + `"}`
}

func newForkCLISubagentDispatcher(t *testing.T, tools []fantasy.AgentTool) *forkCLIDispatcher {
	d := newForkCLITestDispatcher(t, nil, tools...)
	// Built in subagent tools must stay standalone. The test classifies
	// them as script tools only to reach the keyed order they carry.
	delete(d.Env.BuiltinToolNames, messageAgentToolName)
	delete(d.Env.BuiltinToolNames, "wait_agent")
	return d
}

func TestForkCLICoordinatorKeyedOrder(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	gate := newForkCLIGate(t)
	childA, childB := uuid.New(), uuid.New()
	message, wait, tools := newForkCLISubagentTools(gate, childA, true)
	c := newForkCLITestCoordinator(t, newForkCLISubagentDispatcher(t, tools), 4)
	keyA := forkSubagentOrderKey(forkCLISubagentInput(childA))

	sent := goForkCLICall(ctx, c, forkCLITestCall(messageAgentToolName, forkCLISubagentInput(childA)))
	gate.requireStarted(ctx, t)
	first := forkCLIKeyTail(keyA)(c)
	waited := goForkCLICall(ctx, c, forkCLITestCall("wait_agent", forkCLISubagentInput(childA)))
	requireForkCLIState(t, c, func(c *forkCLICoordinator) bool { return c.keyTail[keyA] != first })

	// A call on another child does not wait for childA.
	other := c.Call(ctx, forkCLITestCall(messageAgentToolName, forkCLISubagentInput(childB)))
	require.Equal(t, forkclitool.CallCompleted, other.Result.Status)
	require.Empty(t, wait.calls())

	gate.open()
	failed := testutil.RequireReceive(ctx, t, sent)
	require.Equal(t, forkclitool.CallError, failed.Result.Status)
	require.Equal(t, forkclitool.ErrorToolFailed, failed.Result.Error.Code)
	refused := testutil.RequireReceive(ctx, t, waited)
	require.Equal(t, forkclitool.CallError, refused.Result.Status)
	require.Contains(t, refused.Result.Error.Message, "did not wait")
	require.Empty(t, wait.calls())

	// After a message that went through, wait_agent waits.
	followed := c.Call(ctx, forkCLITestCall("wait_agent", forkCLISubagentInput(childB)))
	require.Equal(t, forkclitool.CallCompleted, followed.Result.Status)
	require.Len(t, wait.calls(), 1)
	require.Len(t, message.calls(), 2)
}

func TestForkCLICoordinatorCanceledWaiterKeepsOrder(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	gate := newForkCLIGate(t)
	child := uuid.New()
	message, wait, tools := newForkCLISubagentTools(gate, child, false)
	c := newForkCLITestCoordinator(t, newForkCLISubagentDispatcher(t, tools), 4)
	key := forkSubagentOrderKey(forkCLISubagentInput(child))
	tail := forkCLIKeyTail(key)

	sent := goForkCLICall(ctx, c, forkCLITestCall(messageAgentToolName, forkCLISubagentInput(child)))
	gate.requireStarted(ctx, t)
	first := tail(c)
	waiterCtx, cancelWaiter := context.WithCancel(ctx)
	second := goForkCLICall(waiterCtx, c, forkCLITestCall(messageAgentToolName, forkCLISubagentInput(child)))
	requireForkCLIState(t, c, func(c *forkCLICoordinator) bool { return c.keyTail[key] != first })
	secondSlot := tail(c)
	cancelWaiter()
	requireForkCLIError(t, testutil.RequireReceive(ctx, t, second), forkclitool.CallCanceled, forkclitool.ErrorCanceled)

	waited := goForkCLICall(ctx, c, forkCLITestCall("wait_agent", forkCLISubagentInput(child)))
	requireForkCLIState(t, c, func(c *forkCLICoordinator) bool { return c.keyTail[key] != secondSlot })
	select {
	case <-waited:
		t.Fatal("wait_agent overtook the message it follows")
	case <-secondSlot:
		t.Fatal("the canceled call settled before the call it follows")
	default:
	}

	gate.open()
	require.Equal(t, forkclitool.CallCompleted, testutil.RequireReceive(ctx, t, sent).Result.Status)
	// The last message to the child did not go, so wait_agent refuses to
	// report the earlier reply as its answer.
	refused := testutil.RequireReceive(ctx, t, waited)
	require.Equal(t, forkclitool.CallError, refused.Result.Status)
	require.Contains(t, refused.Result.Error.Message, "did not wait")
	require.Len(t, message.calls(), 1)
	require.Empty(t, wait.calls())
}

func TestForkCLICoordinatorKeyOverrideFailsClosed(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	childA, childB := uuid.New(), uuid.New()
	hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
		return http.StatusOK, `{"permission":{"decision":"allow","input_override":` + forkCLISubagentInput(childB) + `}}`
	})
	message, _, tools := newForkCLISubagentTools(newForkCLIGate(t), uuid.New(), false)
	d := newForkCLISubagentDispatcher(t, tools)
	d.Hooks = hooks
	c := newForkCLITestCoordinator(t, d, 4)

	outcome := c.Call(ctx, forkCLITestCall(messageAgentToolName, forkCLISubagentInput(childA)))

	requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorInvalidInput)
	require.NoError(t, outcome.Err)
	require.Empty(t, message.calls())
}

func TestForkCLICoordinatorSerialExclusive(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	log := &forkCLITestLog{}
	gate := newForkCLIGate(t)
	logged := func(name string) func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		return func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			log.add(name)
			return fantasy.NewTextResponse(name), nil
		}
	}
	first := newForkCLITestTool("first")
	first.run = func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		if err := gate.wait(ctx); err != nil {
			return fantasy.ToolResponse{}, err
		}
		log.add("first")
		return fantasy.NewTextResponse("first"), nil
	}
	serial := forkCLISerialTestTool{newForkCLITestTool("serial")}
	serial.run = logged("serial")
	later := newForkCLITestTool("later")
	later.run = logged("later")
	c := newForkCLITestCoordinator(t, newForkCLITestDispatcher(t, nil, first, serial, later), 4)

	firstDone := goForkCLICall(ctx, c, forkCLITestCall("first", `{}`))
	gate.requireStarted(ctx, t)
	serialDone := goForkCLICall(ctx, c, forkCLITestCall("serial", `{}`))
	requireForkCLIState(t, c, func(c *forkCLICoordinator) bool { return c.barrier != nil })
	laterDone := goForkCLICall(ctx, c, forkCLITestCall("later", `{}`))
	requireForkCLIState(t, c, func(c *forkCLICoordinator) bool { return len(c.shared) == 1 })
	require.Empty(t, log.all())

	gate.open()
	for _, done := range []<-chan forkCLIOutcome{firstDone, serialDone, laterDone} {
		require.Equal(t, forkclitool.CallCompleted, testutil.RequireReceive(ctx, t, done).Result.Status)
	}
	require.Equal(t, []string{"first", "serial", "later"}, log.all())
}

func TestForkCLICoordinatorSharedLimit(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	gates := []*forkCLIGate{newForkCLIGate(t), newForkCLIGate(t)}
	var runs atomic.Int32
	tool := newForkCLITestTool("plain")
	tool.run = func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
		runs.Add(1)
		var args struct{ Gate int }
		_ = json.Unmarshal([]byte(call.Input), &args)
		if args.Gate > 0 {
			if err := gates[args.Gate-1].wait(ctx); err != nil {
				return fantasy.ToolResponse{}, err
			}
		}
		return fantasy.NewTextResponse("ran"), nil
	}
	c := newForkCLITestCoordinator(t, newForkCLITestDispatcher(t, nil, tool), 2)

	held := forkCLITestCall("plain", `{"gate":1}`)
	firstDone := goForkCLICall(ctx, c, held)
	secondDone := goForkCLICall(ctx, c, forkCLITestCall("plain", `{"gate":2}`))
	gates[0].requireStarted(ctx, t)
	gates[1].requireStarted(ctx, t)

	extra := forkCLITestCall("plain", `{}`)
	busy := c.Call(ctx, extra)
	requireForkCLIError(t, busy, forkclitool.CallError, forkclitool.ErrorBusy)
	require.True(t, busy.Result.Error.Retryable)
	requireForkCLIError(t, c.Call(ctx, held), forkclitool.CallError, forkclitool.ErrorInvalidInput)
	require.EqualValues(t, 2, runs.Load())

	gates[0].open()
	require.Equal(t, forkclitool.CallCompleted, testutil.RequireReceive(ctx, t, firstDone).Result.Status)
	// A busy call may be sent again with the same request ID.
	require.Equal(t, forkclitool.CallCompleted, c.Call(ctx, extra).Result.Status)
	requireForkCLIError(t, c.Call(ctx, extra), forkclitool.CallError, forkclitool.ErrorInvalidInput)
	gates[1].open()
	require.Equal(t, forkclitool.CallCompleted, testutil.RequireReceive(ctx, t, secondDone).Result.Status)
	require.EqualValues(t, 3, runs.Load())
}

func TestForkCLICoordinatorTurnFailureEndsCalls(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	hooks, _ := newForkCLIHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
		if event.ToolName == "broken" {
			return http.StatusInternalServerError, ""
		}
		return http.StatusOK, "{}"
	})
	gate := newForkCLIGate(t)
	running := newForkCLITestTool("running")
	running.run = func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		if err := gate.wait(ctx); err != nil {
			return fantasy.ToolResponse{}, err
		}
		return fantasy.NewTextResponse("done"), nil
	}
	broken := newForkCLITestTool("broken")
	c := newForkCLITestCoordinator(t, newForkCLITestDispatcher(t, hooks, running, broken), 4)

	runningDone := goForkCLICall(ctx, c, forkCLITestCall("running", `{}`))
	gate.requireStarted(ctx, t)
	failed := c.Call(ctx, forkCLITestCall("broken", `{}`))

	require.Error(t, failed.Err)
	require.ErrorIs(t, c.Err(), failed.Err)
	requireForkCLIError(t, testutil.RequireReceive(ctx, t, runningDone), forkclitool.CallUncertain, forkclitool.ErrorUncertain)
	requireForkCLIError(t, c.Call(ctx, forkCLITestCall("running", `{}`)), forkclitool.CallCanceled, forkclitool.ErrorCanceled)
	require.Len(t, running.calls(), 1)
	require.Empty(t, broken.calls())
}

func TestForkCLICoordinatorHalting(t *testing.T) {
	t.Parallel()

	newTool := func() forkCLIHaltingTestTool {
		tool := forkCLIHaltingTestTool{forkCLISerialTestTool{newForkCLITestTool("act")}}
		tool.params = map[string]any{"step": map[string]any{"type": "string"}}
		tool.required = []string{"step"}
		return tool
	}
	requireHalted := func(t *testing.T, outcome forkCLIOutcome) {
		t.Helper()
		requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorToolFailed)
		require.Equal(t, forkCLIHaltedText, outcome.Result.Error.Message)
	}

	t.Run("AfterToolError", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		tool := newTool()
		tool.run = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextErrorResponse("missed the button"), nil
		}
		c := newForkCLITestCoordinator(t, newForkCLITestDispatcher(t, nil, tool), 4)

		first := c.Call(ctx, forkCLITestCall("act", `{"step":"1"}`))
		requireForkCLIError(t, first, forkclitool.CallError, forkclitool.ErrorToolFailed)
		requireHalted(t, c.Call(ctx, forkCLITestCall("act", `{"step":"2"}`)))
		require.Len(t, tool.calls(), 1)
	})

	t.Run("AfterHookDeny", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		var denied atomic.Bool
		hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
			if denied.CompareAndSwap(false, true) {
				return http.StatusOK, `{"permission":{"decision":"deny","reason":"not now"}}`
			}
			return http.StatusOK, "{}"
		})
		tool := newTool()
		c := newForkCLITestCoordinator(t, newForkCLITestDispatcher(t, hooks, tool), 4)

		requireForkCLIError(t, c.Call(ctx, forkCLITestCall("act", `{"step":"1"}`)), forkclitool.CallDenied, forkclitool.ErrorDenied)
		requireHalted(t, c.Call(ctx, forkCLITestCall("act", `{"step":"2"}`)))
		require.Empty(t, tool.calls())
	})

	t.Run("AfterInvalidInput", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		tool := newTool()
		c := newForkCLITestCoordinator(t, newForkCLITestDispatcher(t, nil, tool), 4)

		requireForkCLIError(t, c.Call(ctx, forkCLITestCall("act", `{}`)), forkclitool.CallError, forkclitool.ErrorInvalidInput)
		requireHalted(t, c.Call(ctx, forkCLITestCall("act", `{"step":"2"}`)))
		require.Empty(t, tool.calls())
	})

	t.Run("OtherScriptsUnaffected", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		tool := newTool()
		d := newForkCLITestDispatcher(t, nil, tool)
		failed := newForkCLITestCoordinator(t, d, 4)
		requireForkCLIError(t, failed.Call(ctx, forkCLITestCall("act", `{}`)), forkclitool.CallError, forkclitool.ErrorInvalidInput)

		fresh := newForkCLITestCoordinator(t, d, 4)
		require.Equal(t, forkclitool.CallCompleted, fresh.Call(ctx, forkCLITestCall("act", `{"step":"1"}`)).Result.Status)
	})
}

func TestForkCLICoordinatorClose(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	gate := newForkCLIGate(t)
	tool := newForkCLITestTool("plain")
	tool.run = func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		if err := gate.wait(ctx); err != nil {
			return fantasy.ToolResponse{}, err
		}
		return fantasy.NewTextResponse("done"), nil
	}
	c := newForkCLICoordinator(ctx, newForkCLITestDispatcher(t, nil, tool), 4)

	running := goForkCLICall(ctx, c, forkCLITestCall("plain", `{}`))
	gate.requireStarted(ctx, t)
	c.Close()

	requireForkCLIError(t, testutil.RequireReceive(ctx, t, running), forkclitool.CallUncertain, forkclitool.ErrorUncertain)
	requireForkCLIError(t, c.Call(ctx, forkCLITestCall("plain", `{}`)), forkclitool.CallCanceled, forkclitool.ErrorCanceled)
	require.NoError(t, c.Err())
	require.Len(t, tool.calls(), 1)
}

func TestForkCLICoordinatorUsage(t *testing.T) {
	t.Parallel()

	t.Run("Intervals", func(t *testing.T) {
		t.Parallel()
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		at := func(seconds int) time.Time { return base.Add(time.Duration(seconds) * time.Second) }
		usage := forkCLIScopeUsage{Billed: []chatloop.BilledInterval{
			{Start: at(0), End: at(4)},
			{Start: at(2), End: at(6)},
			{Start: at(10), End: at(12)},
		}}

		require.Equal(t, 8*time.Second, usage.Runtime())
		require.Zero(t, usage.Uncovered(chatloop.BilledInterval{Start: at(0), End: at(12)}))
		require.Equal(t, 2*time.Second, usage.Uncovered(chatloop.BilledInterval{Start: at(1), End: at(11)}))
		require.Equal(t, 8*time.Second, usage.Uncovered(chatloop.BilledInterval{Start: at(20), End: at(30)}))
		require.Zero(t, forkCLIScopeUsage{}.Uncovered(chatloop.BilledInterval{Start: at(0), End: at(1)}))
	})

	t.Run("Calls", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		clock := quartz.NewMock(t)
		start := clock.Now()
		tool := newForkCLITestTool("plain")
		tool.run = func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			var args struct{ Seconds int }
			_ = json.Unmarshal([]byte(call.Input), &args)
			clock.Advance(time.Duration(args.Seconds) * time.Second).MustWait(ctx)
			return fantasy.NewTextResponse("ran"), nil
		}
		hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, `{"permission":{"decision":"deny","reason":"no"}}`
		})
		denied := newForkCLITestTool("denied")
		d := newForkCLITestDispatcher(t, nil, tool, denied)
		d.Clock = clock
		c := newForkCLICoordinator(ctx, d, 4)

		require.Equal(t, forkclitool.CallCompleted, c.Call(ctx, forkCLITestCall("plain", `{"seconds":2}`)).Result.Status)
		require.Equal(t, forkclitool.CallCompleted, c.Call(ctx, forkCLITestCall("plain", `{"seconds":3}`)).Result.Status)
		d.Hooks = hooks
		require.Equal(t, forkclitool.CallDenied, c.Call(ctx, forkCLITestCall("denied", `{}`)).Result.Status)
		usage := c.Close()

		require.Len(t, usage.Billed, 2)
		require.Equal(t, 5*time.Second, usage.Runtime())
		outer := chatloop.BilledInterval{Start: start, End: start.Add(4 * time.Second)}
		require.Equal(t, time.Second, usage.Uncovered(outer))
	})
}
