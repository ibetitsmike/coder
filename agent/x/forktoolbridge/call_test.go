package forktoolbridge_test

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/agent/x/forktoolbridge"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

func newCall(input string) forkclitool.CallRequest {
	return forkclitool.CallRequest{
		Version:   forkclitool.Version,
		RequestID: uuid.New(),
		ToolID:    "builtin:read_file",
		Input:     json.RawMessage(input),
	}
}

func completed() callOutcome {
	return callOutcome{result: forkclitool.CallResult{
		Version: forkclitool.Version, ToolID: "builtin:read_file", Status: forkclitool.CallCompleted,
	}}
}

func TestCall(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	c := h.dial(t)
	id := c.send(forkclitool.MethodCall, newCall(`{}`))
	c.requireError(id, forkclitool.ErrorUsage)
	c.hello()

	req := newCall(`{"path": "/x"}`)
	id = c.send(forkclitool.MethodCall, req)
	ctx := testutil.TryReceive(testutil.Context(t, testutil.WaitShort), t, h.upstream.callCtx)
	require.NoError(t, ctx.Err())
	h.upstream.release <- completed()
	frame := c.read()
	require.Equal(t, id, frame.ID)
	var result forkclitool.CallResult
	require.NoError(t, json.Unmarshal(frame.Result, &result))
	require.Equal(t, req.RequestID, result.RequestID)
	require.Equal(t, forkclitool.CallCompleted, result.Status)
	require.EqualValues(t, 1, h.upstream.calls.Load())
}

func TestCallCapAndCancel(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	h := newHarness(t, nil)
	c := h.dial(t)
	c.hello()

	first := newCall(`{}`)
	firstID := c.send(forkclitool.MethodCall, first)
	testutil.TryReceive(ctx, t, h.upstream.callCtx)

	// The cap is per binding, so another connection is busy too.
	other := h.dial(t)
	other.hello()
	id := other.send(forkclitool.MethodCall, newCall(`{}`))
	other.requireError(id, forkclitool.ErrorBusy)

	id = c.send(forkclitool.MethodCancel, forkclitool.CancelRequest{
		Version: forkclitool.Version, RequestID: first.RequestID, Reason: forkclitool.CancelSignal,
	})
	frame := c.read()
	require.Equal(t, id, frame.ID)
	require.Nil(t, frame.Error)
	require.EqualValues(t, 1, h.upstream.cancels.Load())

	h.upstream.release <- completed()
	frame = c.read()
	require.Equal(t, firstID, frame.ID)
	require.EqualValues(t, 1, h.upstream.calls.Load())
}

func TestResendAttachesToTheSameCall(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	h := newHarness(t, func(cfg *forktoolbridge.Config) {
		cfg.Limits.MaxConcurrentCalls = 2
	})
	first := h.dial(t)
	first.hello()
	req := newCall(`{"path": "/x"}`)
	first.send(forkclitool.MethodCall, req)
	upstreamCtx := testutil.TryReceive(ctx, t, h.upstream.callCtx)

	// A bare close does not cancel the call.
	require.NoError(t, first.conn.Close())

	second := h.dial(t)
	second.hello()
	changed := req
	changed.Input = json.RawMessage(`{"path": "/y"}`)
	id := second.send(forkclitool.MethodCall, changed)
	second.requireError(id, forkclitool.ErrorInvalidInput)

	// The same request, with other whitespace, attaches.
	same := req
	same.Input = json.RawMessage(`{"path":"/x"}`)
	id = second.send(forkclitool.MethodCall, same)
	require.NoError(t, upstreamCtx.Err())
	h.upstream.release <- completed()
	frame := second.read()
	require.Equal(t, id, frame.ID)
	var result forkclitool.CallResult
	require.NoError(t, json.Unmarshal(frame.Result, &result))
	require.Equal(t, req.RequestID, result.RequestID)
	require.EqualValues(t, 1, h.upstream.calls.Load())

	// A resend after the call returned gets the same outcome without a
	// second run.
	id = second.send(forkclitool.MethodCall, req)
	frame = second.read()
	require.Equal(t, id, frame.ID)
	require.Nil(t, frame.Error)
	require.EqualValues(t, 1, h.upstream.calls.Load())
}

func TestResendAfterOutcomeDropped(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	h := newHarness(t, nil)
	c := h.dial(t)
	c.hello()

	// The Server keeps the outcome of the last 16 calls.
	var reqs []forkclitool.CallRequest
	for range 17 {
		req := newCall(`{}`)
		reqs = append(reqs, req)
		id := c.send(forkclitool.MethodCall, req)
		testutil.TryReceive(ctx, t, h.upstream.callCtx)
		h.upstream.release <- completed()
		frame := c.read()
		require.Equal(t, id, frame.ID)
		require.Nil(t, frame.Error)
	}

	id := c.send(forkclitool.MethodCall, reqs[0])
	c.requireError(id, forkclitool.ErrorUncertain)
	changed := reqs[0]
	changed.Input = json.RawMessage(`{"other": true}`)
	id = c.send(forkclitool.MethodCall, changed)
	c.requireError(id, forkclitool.ErrorUncertain)

	id = c.send(forkclitool.MethodCall, reqs[16])
	frame := c.read()
	require.Equal(t, id, frame.ID)
	require.Nil(t, frame.Error)
	require.EqualValues(t, 17, h.upstream.calls.Load())
}

func TestResendAfterRetryableError(t *testing.T) {
	t.Parallel()
	for _, code := range []forkclitool.ErrorCode{forkclitool.ErrorBusy, forkclitool.ErrorUnavailable} {
		t.Run(string(code), func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			h := newHarness(t, nil)
			c := h.dial(t)
			c.hello()

			req := newCall(`{}`)
			id := c.send(forkclitool.MethodCall, req)
			testutil.TryReceive(ctx, t, h.upstream.callCtx)
			h.upstream.release <- callOutcome{err: forkclitool.NewError(code, "not dispatched")}
			frame := c.read()
			require.Equal(t, id, frame.ID)
			require.Equal(t, code, frame.Error.Code)
			require.True(t, frame.Error.Retryable)

			// The call did not run, so a resend forwards it again.
			id = c.send(forkclitool.MethodCall, req)
			testutil.TryReceive(ctx, t, h.upstream.callCtx)
			h.upstream.release <- completed()
			frame = c.read()
			require.Equal(t, id, frame.ID)
			require.Nil(t, frame.Error)
			require.EqualValues(t, 2, h.upstream.calls.Load())
		})
	}
}

func TestClosedConnectionLeavesCallRunning(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	h := newHarness(t, func(cfg *forktoolbridge.Config) { cfg.MaxConns = 1 })
	first := h.dial(t)
	first.hello()
	req := newCall(`{}`)
	first.send(forkclitool.MethodCall, req)
	upstreamCtx := testutil.TryReceive(ctx, t, h.upstream.callCtx)
	require.NoError(t, first.conn.Close())

	// The connection is released while the call still runs.
	second := h.dialAdmitted(t)
	require.NoError(t, upstreamCtx.Err())
	id := second.send(forkclitool.MethodCall, req)
	h.upstream.release <- completed()
	frame := second.read()
	require.Equal(t, id, frame.ID)
	require.Nil(t, frame.Error)
	require.EqualValues(t, 1, h.upstream.calls.Load())
}

func TestDisconnectCancelsCancel(t *testing.T) {
	t.Parallel()
	// maxCancels is the server's cancel slot count per connection.
	const maxCancels = 4
	h := newHarness(t, func(cfg *forktoolbridge.Config) {
		cfg.MaxConns = 1
		fake(cfg).cancelCtx = make(chan context.Context, maxCancels)
	})
	c := h.dial(t)
	c.hello()
	cancel := func() uint64 {
		return c.send(forkclitool.MethodCancel, forkclitool.CancelRequest{
			Version: forkclitool.Version, RequestID: uuid.New(), Reason: forkclitool.CancelSignal,
		})
	}
	var pending []context.Context
	for range maxCancels {
		cancel()
		pending = append(pending, testutil.RequireReceive(testutil.Context(t, testutil.WaitShort), t, h.upstream.cancelCtx))
	}
	// The reader answers one more cancel instead of waiting for a slot.
	c.requireError(cancel(), forkclitool.ErrorBusy)

	require.NoError(t, c.conn.Close())
	for _, ctx := range pending {
		testutil.TryReceive(testutil.Context(t, testutil.WaitShort), t, ctx.Done())
	}
	// The closed connection no longer counts against MaxConns.
	h.dialAdmitted(t)
}

func TestCallFailures(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	h := newHarness(t, nil)
	c := h.dial(t)
	c.hello()

	id := c.send(forkclitool.MethodCall, newCall(`{}`))
	testutil.TryReceive(ctx, t, h.upstream.callCtx)
	h.upstream.release <- callOutcome{err: xerrors.New("link down")}
	frame := c.read()
	require.Equal(t, id, frame.ID)
	require.Equal(t, forkclitool.ErrorUncertain, frame.Error.Code)
	require.False(t, frame.Error.Retryable)
	require.NotContains(t, frame.Error.Message, "link down")

	bigCall := newCall(`{}`)
	id = c.send(forkclitool.MethodCall, bigCall)
	testutil.TryReceive(ctx, t, h.upstream.callCtx)
	big := completed()
	big.result.Content = []forkclitool.Content{{Type: "text", Text: strings.Repeat("x", int(testLimits.MaxResultBytes))}}
	h.upstream.release <- big
	// The oversized result is checked when the call ends, so only a small
	// error is kept, and a resend gets it without a second run.
	requireRan := func(id uint64) {
		t.Helper()
		frame := c.read()
		require.Equal(t, id, frame.ID)
		require.Equal(t, forkclitool.ErrorUncertain, frame.Error.Code)
		require.Contains(t, frame.Error.Message, "the call ran")
	}
	requireRan(id)
	requireRan(c.send(forkclitool.MethodCall, bigCall))

	invalid := newCall(`{}`)
	invalid.ToolID = "not a tool"
	id = c.send(forkclitool.MethodCall, invalid)
	c.requireError(id, forkclitool.ErrorUnknownTool)
	require.EqualValues(t, 2, h.upstream.calls.Load())
}

func TestExpiryAnswersPendingCall(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	h := newHarness(t, func(cfg *forktoolbridge.Config) {
		cfg.ExpiresAt = cfg.Clock.Now().Add(time.Second)
	})
	c := h.dial(t)
	c.hello()
	c.send(forkclitool.MethodCall, newCall(`{}`))
	upstreamCtx := testutil.TryReceive(ctx, t, h.upstream.callCtx)

	h.clock.Advance(time.Second).MustWait(ctx)
	require.Error(t, upstreamCtx.Err())
	// The pending call is answered before the connection closes.
	c.requireError(c.next, forkclitool.ErrorUncertain)
	c.requireClosed()
	_, err := net.Dial("unix", h.path)
	require.Error(t, err)
}
