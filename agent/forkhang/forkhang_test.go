package forkhang_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/agent/forkhang"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// Work that hangs lets its caller go LeaveGrace after its context ended. It
// keeps the slot, so callers after it start nothing and leave with their
// contexts, until it returns.
func TestDo_HangKeepsOneGoroutine(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	clock := quartz.NewMock(t)
	leave := clock.Trap().NewTimer("forkhang", "leave")
	defer leave.Close()
	var (
		slot    forkhang.Slot
		started atomic.Int32
	)
	hang := make(chan struct{})
	begun := make(chan struct{}, 1)
	work := func(context.Context) (string, error) {
		started.Add(1)
		begun <- struct{}{}
		<-hang
		return "done", nil
	}
	callCtx, cancel := context.WithCancel(ctx)
	first := make(chan error, 1)
	go func() {
		_, err := forkhang.Do(callCtx, clock, &slot, work)
		first <- err
	}()
	testutil.TryReceive(ctx, t, begun)
	cancel()
	leave.MustWait(ctx).MustRelease(ctx)
	clock.Advance(forkhang.LeaveGrace).MustWait(ctx)
	require.ErrorIs(t, testutil.TryReceive(ctx, t, first), context.Canceled)

	for range 3 {
		callCtx, cancel := context.WithCancel(ctx)
		next := make(chan error, 1)
		go func() {
			_, err := forkhang.Do(callCtx, clock, &slot, work)
			next <- err
		}()
		cancel()
		require.ErrorIs(t, testutil.TryReceive(ctx, t, next), context.Canceled)
	}
	require.EqualValues(t, 1, started.Load())

	close(hang)
	got, err := forkhang.Do(ctx, clock, &slot, work)
	require.NoError(t, err)
	require.Equal(t, "done", got)
	require.EqualValues(t, 2, started.Load())
}

// Work that returns when its context ends still hands over its result.
func TestDo_WaitsForWorkThatStops(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
	var slot forkhang.Slot
	got, err := forkhang.Do(ctx, quartz.NewMock(t), &slot, func(ctx context.Context) (string, error) {
		cancel()
		<-ctx.Done()
		return "stopped", nil
	})
	require.NoError(t, err)
	require.Equal(t, "stopped", got)
}

// A pass that hangs holds its caller for PassWait and later callers not at
// all. When it returns, onLate runs and only the newest waiting pass does.
func TestPasses_Overdue(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	clock := quartz.NewMock(t)
	wait := clock.Trap().NewTimer("forkhang", "pass")
	var passes forkhang.Passes
	hang := make(chan struct{})
	late := make(chan struct{}, 1)
	onLate := func() { late <- struct{}{} }
	returned := make(chan struct{})
	go func() {
		passes.Run(ctx, clock, func() { <-hang }, onLate)
		close(returned)
	}()
	wait.MustWait(ctx).MustRelease(ctx)
	require.False(t, passes.Overdue())
	clock.Advance(forkhang.PassWait).MustWait(ctx)
	testutil.TryReceive(ctx, t, returned)
	require.True(t, passes.Overdue())
	require.True(t, passes.Left())
	wait.Close()

	var skipped atomic.Bool
	ran := make(chan struct{})
	passes.Run(ctx, clock, func() { skipped.Store(true) }, onLate)
	passes.Run(ctx, clock, func() { close(ran) }, onLate)

	close(hang)
	testutil.TryReceive(ctx, t, late)
	testutil.TryReceive(ctx, t, ran)
	require.False(t, skipped.Load(), "the newest pass replaces the one before it")
	require.False(t, passes.Overdue())
	done := false
	passes.Run(ctx, clock, func() { done = true }, onLate)
	require.True(t, done, "callers wait again")
	require.False(t, passes.Left())
	require.Empty(t, late)
}

// A caller whose context ends leaves its pass behind, also while that pass
// still waits for the one of another caller.
func TestPasses_LeftWaiting(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	clock := quartz.NewMock(t)
	var passes forkhang.Passes
	begun, hang := make(chan struct{}), make(chan struct{})
	go passes.Run(ctx, clock, func() { close(begun); <-hang }, nil)
	testutil.TryReceive(ctx, t, begun)
	require.False(t, passes.Left())

	ended, cancel := context.WithCancel(ctx)
	cancel()
	passes.Run(ended, clock, func() {}, nil)
	require.True(t, passes.Left())
	require.False(t, passes.Overdue())

	close(hang)
	passes.Run(ctx, clock, func() {}, nil)
	require.False(t, passes.Left())
}
