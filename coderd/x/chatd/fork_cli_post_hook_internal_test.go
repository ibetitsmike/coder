package chatd

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIPostHookHarness is a bridge whose calls are journaled and whose
// post tool use hook of todo_read waits for a gate.
type forkCLIPostHookHarness struct {
	*forkCLIBridgeHarness
	journal  forkCLIJournalFixture
	consumer *forkCLIHookConsumer
	gate     *forkCLIGate
}

func newForkCLIPostHookHarness(ctx context.Context, t *testing.T, timeout time.Duration, status int) *forkCLIPostHookHarness {
	t.Helper()
	var gate *forkCLIGate
	hooks, consumer := newForkCLITimedHookTrigger(t, timeout, func(e forkCLIHookEvent) (int, string) {
		if e.Type == agenthooks.EventPostToolUse {
			_ = gate.wait(ctx)
			return status, "{}"
		}
		return http.StatusOK, "{}"
	})
	// The gate is made after the hook server, so it opens before the server
	// closes.
	gate = newForkCLIGate(t)
	h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, hooks, newForkCLITestTool("todo_read")))
	f := newForkCLIJournalFixture(t)
	scope := f.scope(t)
	scope.ProcessID = h.d.Scope.ProcessID
	f.grant(t, h.d, scope)
	h.agent.chatID = h.d.Scope.ChatID
	h.req.Journal = scope
	return &forkCLIPostHookHarness{forkCLIBridgeHarness: h, journal: f, consumer: consumer, gate: gate}
}

func (h *forkCLIPostHookHarness) postHooks() int {
	n := 0
	for _, e := range h.consumer.recorded() {
		if e.Type == agenthooks.EventPostToolUse {
			n++
		}
	}
	return n
}

func (h *forkCLIPostHookHarness) requireState(ctx context.Context, t *testing.T, requestID uuid.UUID, state forkclitool.EventState) {
	t.Helper()
	row, ok := h.journal.row(ctx, t, requestID)
	require.True(t, ok)
	require.Equal(t, string(state), row.State)
}

// TestForkCLIBridgePostHookOutlivesCall checks that the post tool use hook
// of a call that ran runs to its end when the script cancels the call, the
// call times out, the bash call ends or the grant's lifetime closes the
// bridge. The call keeps the outcome of its run and the turn goes on.
func TestForkCLIBridgePostHookOutlivesCall(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// prepare runs before the call is sent. It returns what runs after.
		prepare func(ctx context.Context, h *forkCLIPostHookHarness, b *forkCLIBridge) func()
		// cut ends the call's context while its post tool use hook waits.
		// It returns the report of a Close it started, or nil.
		cut func(ctx context.Context, t *testing.T, h *forkCLIPostHookHarness, b *forkCLIBridge, peer *forkCLIBridgePeer, requestID uuid.UUID) <-chan forkCLIBridgeReport
		// answered is set when the script still reads the call's result.
		answered bool
		// cancel is set when the script canceled the call with frame 2.
		cancel bool
	}{
		{
			name: "ScriptCancel",
			cut: func(ctx context.Context, t *testing.T, h *forkCLIPostHookHarness, _ *forkCLIBridge, peer *forkCLIBridgePeer, requestID uuid.UUID) <-chan forkCLIBridgeReport {
				trap := h.clock.Trap().NewTimer("forkcli", "bridge", "cancel")
				defer trap.Close()
				peer.send(ctx, 2, forkclitool.MethodCancel, forkCLIBridgeCancelRequest(requestID))
				// The cancel waits for the call only after it canceled it.
				trap.MustWait(ctx).MustRelease(ctx)
				return nil
			},
			answered: true,
			cancel:   true,
		},
		{
			name: "CallTimeout",
			prepare: func(ctx context.Context, h *forkCLIPostHookHarness, _ *forkCLIBridge) func() {
				trap := h.clock.Trap().AfterFunc("forkcli", "bridge", "call")
				return func() {
					trap.MustWait(ctx).MustRelease(ctx)
					trap.Close()
				}
			},
			cut: func(ctx context.Context, t *testing.T, h *forkCLIPostHookHarness, _ *forkCLIBridge, _ *forkCLIBridgePeer, _ uuid.UUID) <-chan forkCLIBridgeReport {
				h.clock.Advance(time.Duration(h.req.Limits.CallTimeoutMS) * time.Millisecond).MustWait(ctx)
				return nil
			},
			answered: true,
		},
		{
			name: "BashEnd",
			cut: func(ctx context.Context, t *testing.T, _ *forkCLIPostHookHarness, b *forkCLIBridge, _ *forkCLIBridgePeer, _ uuid.UUID) <-chan forkCLIBridgeReport {
				closed := make(chan forkCLIBridgeReport, 1)
				go func() { closed <- b.Close() }()
				requireForkCLIBridgeDone(ctx, t, b)
				return closed
			},
		},
		{
			name: "GrantTTL",
			prepare: func(ctx context.Context, h *forkCLIPostHookHarness, b *forkCLIBridge) func() {
				// The call starts close to the end of the grant, so its own
				// timeout falls after the grant's.
				callTimeout := time.Duration(h.req.Limits.CallTimeoutMS) * time.Millisecond
				h.clock.Advance(h.clock.Until(b.grant.ExpiresAt) - callTimeout/2).MustWait(ctx)
				return func() {}
			},
			cut: func(ctx context.Context, t *testing.T, h *forkCLIPostHookHarness, b *forkCLIBridge, _ *forkCLIBridgePeer, _ uuid.UUID) <-chan forkCLIBridgeReport {
				h.clock.Advance(h.clock.Until(b.grant.ExpiresAt)).MustWait(ctx)
				requireForkCLIBridgeDone(ctx, t, b)
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIPostHookHarness(ctx, t, testutil.WaitShort, http.StatusOK)
			b, peer := h.startBridged(ctx, t)
			admitted := func() {}
			if tc.prepare != nil {
				admitted = tc.prepare(ctx, h, b)
			}
			requestID := uuid.New()

			peer.send(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(requestID, "todo_read", `{}`))
			admitted()
			h.gate.requireStarted(ctx, t)
			closed := tc.cut(ctx, t, h, b, peer, requestID)
			h.gate.open()

			if tc.answered {
				called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.recv(ctx, 1))
				require.Equal(t, forkclitool.CallCompleted, called.Status)
				require.Nil(t, called.Error)
			}
			if tc.cancel {
				canceled := forkCLIBridgeResult[forkclitool.CancelResult](t, peer.recv(ctx, 2))
				require.Equal(t, forkclitool.CallCompleted, canceled.Status)
			}
			if closed == nil {
				done := make(chan forkCLIBridgeReport, 1)
				go func() { done <- b.Close() }()
				closed = done
			}
			report := testutil.RequireReceive(ctx, t, closed)
			require.NoError(t, report.Err, "the turn goes on")
			require.Len(t, report.HookResults, 2, "the pre and post tool use hook results are kept")
			require.Equal(t, 1, h.postHooks(), "the post tool use hook ran once")
			require.Equal(t, forkclitool.CallCompleted, forkCLIBridgeCallStatus(t, b, requestID))
			h.requireState(ctx, t, requestID, forkclitool.EventCompleted)
		})
	}
}

// TestForkCLIBridgePostHookInterrupt checks that a turn interrupt ends the
// wait for a post tool use hook without failing the turn. The tool ran, so
// the call keeps the outcome of its run and the hook results it collected.
func TestForkCLIBridgePostHookInterrupt(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIPostHookHarness(ctx, t, testutil.WaitShort, http.StatusOK)
	turnCtx, interrupt := context.WithCancel(ctx)
	defer interrupt()
	b, err := h.start(turnCtx, t)
	require.NoError(t, err)
	peer := testutil.RequireReceive(ctx, t, h.agent.peers)
	t.Cleanup(func() { _ = peer.ws.CloseNow() })
	requestID := uuid.New()

	peer.send(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(requestID, "todo_read", `{}`))
	h.gate.requireStarted(ctx, t)
	interrupt()

	report := b.Close()
	require.NoError(t, report.Err, "an interrupt is not a hook failure")
	require.Len(t, report.HookResults, 1, "the pre tool use hook result is kept")
	require.Equal(t, 1, h.postHooks())
	require.Equal(t, forkclitool.CallCompleted, forkCLIBridgeCallStatus(t, b, requestID))
	h.requireState(ctx, t, requestID, forkclitool.EventCompleted)
}

// TestForkCLIBridgePostHookFailure checks that a post tool use hook that
// fails or times out on its own still fails the turn.
func TestForkCLIBridgePostHookFailure(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		timeout time.Duration
		status  int
		// open lets the hook answer at once.
		open bool
	}{
		{name: "ServerError", timeout: testutil.WaitShort, status: http.StatusInternalServerError, open: true},
		// The hook never answers within its timeout.
		{name: "Timeout", timeout: testutil.IntervalFast, status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIPostHookHarness(ctx, t, tc.timeout, tc.status)
			if tc.open {
				h.gate.open()
			}
			b, peer := h.startBridged(ctx, t)
			requestID := uuid.New()

			called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(requestID, "todo_read", `{}`)))
			require.Equal(t, forkclitool.CallError, called.Status)
			require.Equal(t, forkclitool.ErrorTurnFailed, called.Error.Code)
			require.Error(t, b.Close().Err)
			// A hook that times out may end before its request reaches
			// the consumer.
			if tc.open {
				require.Equal(t, 1, h.postHooks())
			}
		})
	}
}
