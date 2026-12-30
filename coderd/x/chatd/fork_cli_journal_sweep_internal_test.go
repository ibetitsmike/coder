package chatd

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// TestForkCLIJournalSweepLoop covers the worker loop: it sweeps on its
// ticker and stops with its context.
func TestForkCLIJournalSweepLoop(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	trap := f.clock.Trap().NewTicker("chatd", "cli-journal-sweep")
	defer trap.Close()

	// A worker claimed a script tool call and was lost.
	inv := forkCLITestCall("todo_read", `{}`)
	start := f.scope(t).start(inv)
	_, err := f.journal.Begin(ctx, start)
	require.NoError(t, err)

	loopCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runForkCLIJournalSweep(loopCtx, f.db, f.clock, slogtest.Make(t, nil), forkCLIJournalSweepInterval)
	}()
	trap.MustWait(ctx).MustRelease(ctx)

	// The call ends once its lease expired more than one lease ago.
	for elapsed := time.Duration(0); elapsed <= 2*forkclijournal.DefaultLease; elapsed += forkCLIJournalSweepInterval {
		f.clock.Advance(forkCLIJournalSweepInterval).MustWait(ctx)
	}
	testutil.Eventually(ctx, t, func(ctx context.Context) bool {
		row, ok := f.row(ctx, t, inv.RequestID)
		return ok && row.State == string(forkclitool.EventUncertain)
	}, testutil.IntervalFast)

	cancel()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("the sweep loop did not stop with its context")
	}
}

// TestForkCLIJournalSweepMatchesRetry covers a script tool call that a lost
// worker left open. A retry after the sweep reads the outcome that a retry
// reads when no sweep came.
func TestForkCLIJournalSweepMatchesRetry(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	tool := newForkCLITestTool("todo_read")
	scope := f.scope(t)

	// claim makes a lost worker claim a script tool call.
	claim := func(inv forkCLIInvocation) {
		start := scope.start(inv)
		start.Owner = uuid.New()
		_, err := f.journal.Begin(ctx, start)
		require.NoError(t, err)
	}
	swept := forkCLITestCall("todo_read", `{"n":1}`)
	claim(swept)
	f.clock.Advance(forkCLIJournalLease + time.Second).MustWait(ctx)
	unswept := forkCLITestCall("todo_read", `{"n":2}`)
	claim(unswept)
	f.clock.Advance(forkCLIJournalLease + time.Second).MustWait(ctx)

	// Only the older call expired more than one lease ago.
	ended, err := forkclijournal.New(f.db, f.clock, forkclijournal.DefaultLease).
		Sweep(ctx, slogtest.Make(t, nil), forkclijournal.DefaultLease, forkclijournal.DefaultRerunGrace, forkCLIJournalSweepLimit)
	require.NoError(t, err)
	require.Equal(t, 1, ended)
	row, ok := f.row(ctx, t, swept.RequestID)
	require.True(t, ok)
	require.Equal(t, string(forkclitool.EventUncertain), row.State)
	row, ok = f.row(ctx, t, unswept.RequestID)
	require.True(t, ok)
	require.Equal(t, string(forkclitool.EventStarted), row.State, "the newer call waits for its retry")

	c := f.coordinator(t, newForkCLITestDispatcher(t, nil, tool), scope)
	afterSweep := c.Call(ctx, swept)
	requireForkCLIError(t, afterSweep, forkclitool.CallUncertain, forkclitool.ErrorUncertain)
	require.Nil(t, afterSweep.Billed)
	withoutSweep := c.Call(ctx, unswept)
	requireForkCLIError(t, withoutSweep, forkclitool.CallUncertain, forkclitool.ErrorUncertain)
	require.Nil(t, withoutSweep.Billed)
	require.Empty(t, tool.calls(), "neither lost call runs again")

	for _, inv := range []forkCLIInvocation{swept, unswept} {
		row, ok := f.row(ctx, t, inv.RequestID)
		require.True(t, ok)
		require.Equal(t, string(forkclitool.EventUncertain), row.State)
	}
	require.Empty(t, c.Close().Billed, "a lost call bills nothing")
}
