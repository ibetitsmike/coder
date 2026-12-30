package forkclijournal_test

import (
	"context"
	"encoding/json"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// TestReconcile proves a lost call with associations that is not replay
// safe is reconciled instead of run again, and that the lost owner cannot
// add to it.
func TestReconcile(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	spawn := f.start(`{"prompt":"x"}`, false)
	first, err := f.journal.Begin(ctx, spawn)
	require.NoError(t, err)
	child := forkclitool.Association{Kind: "chat", ID: uuid.NewString()}
	require.NoError(t, f.journal.Associate(ctx, spawn.Key, first.Fence, child))
	require.NoError(t, f.journal.Associate(ctx, spawn.Key, first.Fence, child), "a repeated association is one")
	f.clock.Advance(2 * time.Minute)
	claim, err := f.journal.Begin(ctx, spawn)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Reconcile, claim.Decision)
	require.Equal(t, []forkclitool.Association{child}, claim.Associations)
	require.ErrorIs(t, f.journal.Associate(ctx, spawn.Key, first.Fence, child), forkclijournal.ErrFenced)
	require.NoError(t, f.journal.Finish(ctx, spawn.Key, claim.Fence, completed(spawn, "child done")))
	require.ErrorIs(t, f.journal.Associate(ctx, spawn.Key, claim.Fence, child), forkclijournal.ErrFenced, "a finished call takes no association")

	events := f.events(ctx, t)
	require.Equal(t, []forkclitool.EventState{"started", "associated", "completed"}, states(events, spawn.Key.RequestID))
	require.Equal(t, child.ID, events[1].AssociationID)
}

// TestRerunAssociated proves a lost replay safe call runs again even when it
// created a child, keeps its associations, and records the same child once.
func TestRerunAssociated(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	spawn := f.start(`{"prompt":"x"}`, true)
	first, err := f.journal.Begin(ctx, spawn)
	require.NoError(t, err)
	child := forkclitool.Association{Kind: "chat", ID: uuid.NewString()}
	require.NoError(t, f.journal.Associate(ctx, spawn.Key, first.Fence, child))
	f.clock.Advance(2 * time.Minute)
	claim, err := f.journal.Begin(ctx, spawn)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Dispatch, claim.Decision)
	require.Greater(t, claim.Fence, first.Fence)
	require.Equal(t, []forkclitool.Association{child}, claim.Associations)
	require.ErrorIs(t, f.journal.Associate(ctx, spawn.Key, first.Fence, child), forkclijournal.ErrFenced)
	require.NoError(t, f.journal.Associate(ctx, spawn.Key, claim.Fence, child), "the rerun finds the same child")
	require.NoError(t, f.journal.Finish(ctx, spawn.Key, claim.Fence, completed(spawn, "child done")))

	require.Equal(t, []forkclitool.EventState{"started", "associated", "completed"}, states(f.events(ctx, t), spawn.Key.RequestID))
	var assocs []forkclitool.Association
	require.NoError(t, json.Unmarshal(f.call(ctx, t, spawn).Associations, &assocs))
	require.Equal(t, []forkclitool.Association{child}, assocs, "the same child is recorded once")
}

// TestRerunNeedsCurrentReplaySafe proves a lost call runs again only while
// the retry still declares it replay safe. A call that is replay safe only
// by its first run ends uncertain, or reconciles what it created.
func TestRerunNeedsCurrentReplaySafe(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		retrySafe  bool
		associated bool
		want       forkclijournal.Decision
	}{
		{name: "BothSafe", retrySafe: true, want: forkclijournal.Dispatch},
		{name: "BothSafeAssociated", retrySafe: true, associated: true, want: forkclijournal.Dispatch},
		{name: "RetryUnsafe", want: forkclijournal.Replay},
		{name: "RetryUnsafeAssociated", associated: true, want: forkclijournal.Reconcile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := testutil.Context(t, testutil.WaitLong)

			first := f.start(`{"prompt":"x"}`, true)
			claim, err := f.journal.Begin(ctx, first)
			require.NoError(t, err)
			if tc.associated {
				child := forkclitool.Association{Kind: "chat", ID: uuid.NewString()}
				require.NoError(t, f.journal.Associate(ctx, first.Key, claim.Fence, child))
			}
			f.clock.Advance(2 * time.Minute)
			retry := first
			retry.ReplaySafe = tc.retrySafe
			got, err := f.journal.Begin(ctx, retry)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.Decision)
			if tc.want == forkclijournal.Replay {
				require.Equal(t, forkclitool.CallUncertain, got.Result.Status)
				require.Equal(t, forkclitool.ErrorUncertain, got.Result.Error.Code)
				return
			}
			require.Greater(t, got.Fence, claim.Fence)
			f.events(ctx, t)
		})
	}
}

// TestCancel proves a cancel fences out the running worker, ends an open
// call uncertain, since it may have had its effect, and leaves a finished
// call alone.
func TestCancel(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	safe := f.start(`{}`, true)
	safeClaim, err := f.journal.Begin(ctx, safe)
	require.NoError(t, err)
	unsafe := f.start(`{}`, false)
	_, err = f.journal.Begin(ctx, unsafe)
	require.NoError(t, err)
	done := f.start(`{}`, false)
	doneClaim, err := f.journal.Begin(ctx, done)
	require.NoError(t, err)
	require.NoError(t, f.journal.Finish(ctx, done.Key, doneClaim.Fence, completed(done, "ok")))

	for s, want := range map[*forkclijournal.Start]forkclitool.CallStatus{
		&safe: forkclitool.CallUncertain, &unsafe: forkclitool.CallUncertain, &done: forkclitool.CallCompleted,
	} {
		status, err := f.journal.Cancel(ctx, s.Key, forkclitool.CancelTurnInterrupt)
		require.NoError(t, err)
		require.Equal(t, want, status)
	}
	require.ErrorIs(t, f.journal.Finish(ctx, safe.Key, safeClaim.Fence, completed(safe, "late")), forkclijournal.ErrFenced)
	claim, err := f.journal.Begin(ctx, safe)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Replay, claim.Decision)
	require.Equal(t, forkclitool.ErrorUncertain, claim.Result.Error.Code)
	f.events(ctx, t)
}

// TestDeliver proves each hand-off of an outcome is counted, and that only
// the first few become events.
func TestDeliver(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	s := f.start(`{}`, true)
	_, err := f.journal.Deliver(ctx, s.Key)
	require.ErrorIs(t, err, forkclijournal.ErrNotFound)
	claim, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	_, err = f.journal.Deliver(ctx, s.Key)
	require.Error(t, err, "an open call has nothing to deliver")
	require.NoError(t, f.journal.Finish(ctx, s.Key, claim.Fence, completed(s, "ok")))

	for want := 1; want <= 10; want++ {
		got, err := f.journal.Deliver(ctx, s.Key)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	events := f.events(ctx, t)
	got := states(events, s.Key.RequestID)
	require.Len(t, got, 2+8, "delivery events stop at eight")
	require.EqualValues(t, 8, events[len(events)-1].Attempt)
	require.EqualValues(t, 10, f.call(ctx, t, s).Deliveries)
}

// TestSweep proves the sweep ends calls whose owner and CLI are both gone,
// after the grace a reconnect gets. The chat does not run, so no rerun
// comes and a replay safe call ends after the same grace.
func TestSweep(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	safe := f.start(`{}`, true)
	_, err := f.journal.Begin(ctx, safe)
	require.NoError(t, err)
	unsafe := f.start(`{}`, false)
	_, err = f.journal.Begin(ctx, unsafe)
	require.NoError(t, err)

	f.clock.Advance(90 * time.Second)
	ended, err := f.journal.Sweep(ctx, slogtest.Make(t, nil), time.Minute, forkclijournal.DefaultRerunGrace, 10)
	require.NoError(t, err)
	require.Zero(t, ended, "a reconnect still has time to retry")
	f.clock.Advance(time.Minute)
	ended, err = f.journal.Sweep(ctx, slogtest.Make(t, nil), time.Minute, forkclijournal.DefaultRerunGrace, 10)
	require.NoError(t, err)
	require.Equal(t, 2, ended)
	ended, err = f.journal.Sweep(ctx, slogtest.Make(t, nil), time.Minute, forkclijournal.DefaultRerunGrace, 10)
	require.NoError(t, err)
	require.Zero(t, ended, "an ended call is not listed again")

	_, calls, _, err := f.journal.Snapshot(ctx, f.chat.ID, forkclijournal.Page{}, 10)
	require.NoError(t, err)
	got := map[uuid.UUID]forkclitool.EventState{}
	for _, c := range calls {
		got[c.Key.RequestID] = c.State
		require.NotNil(t, c.FinishedAt)
	}
	require.Equal(t, forkclitool.EventUncertain, got[safe.Key.RequestID])
	require.Equal(t, forkclitool.EventUncertain, got[unsafe.Key.RequestID])
	events := f.events(ctx, t)
	require.Equal(t, []forkclitool.EventState{"started", "uncertain"}, states(events, safe.Key.RequestID))
	require.Equal(t, []forkclitool.EventState{"started", "uncertain"}, states(events, unsafe.Key.RequestID))
}

// TestSweepConcurrent proves two sweeps at once end a call once, with one
// event.
func TestSweepConcurrent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	s := f.start(`{}`, false)
	_, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	f.clock.Advance(3 * time.Minute)

	var wg sync.WaitGroup
	results := make([]int, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Go(func() {
			results[i], errs[i] = f.journal.Sweep(ctx, slogtest.Make(t, nil), time.Minute, forkclijournal.DefaultRerunGrace, 10)
		})
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, 1, results[0]+results[1])
	require.Equal(t, []forkclitool.EventState{"started", "uncertain"}, states(f.events(ctx, t), s.Key.RequestID))
}

// TestSweepArchived proves a call of an archived chat ends like any other,
// once, so the sweep does not warn about it on every tick.
func TestSweepArchived(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	s := f.start(`{}`, false)
	_, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	_, err = f.db.ArchiveChatByID(ctx, f.chat.ID)
	require.NoError(t, err)
	f.clock.Advance(3 * time.Minute)

	sink := testutil.NewFakeSink(t)
	ended, err := f.journal.Sweep(ctx, sink.Logger(), time.Minute, forkclijournal.DefaultRerunGrace, 10)
	require.NoError(t, err)
	require.Equal(t, 1, ended)
	ended, err = f.journal.Sweep(ctx, sink.Logger(), time.Minute, forkclijournal.DefaultRerunGrace, 10)
	require.NoError(t, err)
	require.Zero(t, ended)
	require.Empty(t, sink.Entries())
	require.Equal(t, []forkclitool.EventState{"started", "uncertain"}, states(f.events(ctx, t), s.Key.RequestID))
}

// TestSweepRerunGrace proves the sweep spares a lost replay safe call for
// the rerun grace while a rerun may still claim it, and ends every other
// lost call after one lease.
func TestSweepRerunGrace(t *testing.T) {
	t.Parallel()
	archive := func(ctx context.Context, t *testing.T, f fixture) {
		_, err := f.db.ArchiveChatByID(ctx, f.chat.ID)
		require.NoError(t, err)
	}
	deleteMessage := func(ctx context.Context, t *testing.T, f fixture) {
		require.NoError(t, f.db.SoftDeleteChatMessagesAfterID(ctx, database.SoftDeleteChatMessagesAfterIDParams{ChatID: f.chat.ID, AfterID: f.msg.ID - 1}))
	}
	newerMessage := func(_ context.Context, t *testing.T, f fixture) {
		dbgen.ChatMessage(t, f.db, database.ChatMessage{ChatID: f.chat.ID, Role: database.ChatMessageRoleAssistant})
	}
	running, waiting := database.ChatStatusRunning, database.ChatStatusWaiting
	cases := []struct {
		name       string
		status     database.ChatStatus
		replaySafe bool
		expiredAgo time.Duration
		change     func(ctx context.Context, t *testing.T, f fixture)
		ends       bool
	}{
		{name: "RerunWithinGrace", status: running, replaySafe: true, expiredAgo: 5 * time.Minute},
		{name: "RerunGraceOver", status: running, replaySafe: true, expiredAgo: 16 * time.Minute, ends: true},
		{name: "NotReplaySafe", status: running, expiredAgo: 2 * time.Minute, ends: true},
		{name: "ChatNotRunning", status: waiting, replaySafe: true, expiredAgo: 2 * time.Minute, ends: true},
		{name: "ChatArchived", status: running, replaySafe: true, expiredAgo: 2 * time.Minute, change: archive, ends: true},
		{name: "MessageDeleted", status: running, replaySafe: true, expiredAgo: 2 * time.Minute, change: deleteMessage, ends: true},
		{name: "NewerAssistantMessage", status: running, replaySafe: true, expiredAgo: 2 * time.Minute, change: newerMessage, ends: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureStatus(t, tc.status)
			ctx := testutil.Context(t, testutil.WaitLong)
			s := f.start(`{}`, tc.replaySafe)
			first, err := f.journal.Begin(ctx, s)
			require.NoError(t, err)
			if tc.change != nil {
				tc.change(ctx, t, f)
			}
			f.clock.Advance(forkclijournal.DefaultLease + tc.expiredAgo)

			ended, err := f.journal.Sweep(ctx, slogtest.Make(t, nil), forkclijournal.DefaultLease, forkclijournal.DefaultRerunGrace, 10)
			require.NoError(t, err)
			if tc.ends {
				require.Equal(t, 1, ended)
				require.Equal(t, forkclitool.EventUncertain, forkclitool.EventState(f.call(ctx, t, s).State))
				return
			}
			require.Zero(t, ended, "a rerun may still claim the call")
			claim, err := f.journal.Begin(ctx, s)
			require.NoError(t, err)
			require.Equal(t, forkclijournal.Dispatch, claim.Decision, "the rerun runs the call again")
			require.Greater(t, claim.Fence, first.Fence)
			row := f.call(ctx, t, s)
			require.Equal(t, s.Key.ProviderCallID, row.ProviderCallID, "the rerun keeps the call")
			require.Equal(t, claim.Fence, row.Fence)
		})
	}
}

// TestSweepRerunRace proves a sweep and a rerun that race for a lost replay
// safe call have one winner. Either the sweep ends the call and the rerun
// replays that outcome, or the rerun takes the call and the sweep, fenced
// out, writes nothing.
func TestSweepRerunRace(t *testing.T) {
	t.Parallel()
	f := newFixtureStatus(t, database.ChatStatusRunning)
	ctx := testutil.Context(t, testutil.WaitLong)
	for range 10 {
		s := f.start(`{}`, true)
		first, err := f.journal.Begin(ctx, s)
		require.NoError(t, err)
		f.clock.Advance(forkclijournal.DefaultLease + forkclijournal.DefaultRerunGrace + time.Minute)

		var (
			wg               sync.WaitGroup
			ended            int
			claim            forkclijournal.Claim
			sweepErr, runErr error
		)
		wg.Go(func() {
			ended, sweepErr = f.journal.Sweep(ctx, slogtest.Make(t, nil), forkclijournal.DefaultLease, forkclijournal.DefaultRerunGrace, 10)
		})
		wg.Go(func() {
			claim, runErr = f.journal.Begin(ctx, s)
		})
		wg.Wait()
		require.NoError(t, sweepErr)
		require.NoError(t, runErr)

		row := f.call(ctx, t, s)
		if ended == 1 {
			require.Equal(t, forkclijournal.Replay, claim.Decision, "the rerun replays the sweep's outcome")
			require.Equal(t, forkclitool.CallUncertain, claim.Result.Status)
			require.Equal(t, forkclitool.EventUncertain, forkclitool.EventState(row.State))
			continue
		}
		require.Zero(t, ended)
		require.Equal(t, forkclijournal.Dispatch, claim.Decision)
		require.Greater(t, claim.Fence, first.Fence)
		require.Equal(t, claim.Fence, row.Fence, "the sweep did not move the fence")
		require.False(t, forkclitool.EventState(row.State).Terminal(), "the sweep wrote nothing")
		require.NoError(t, f.journal.Finish(ctx, s.Key, claim.Fence, completed(s, "rerun")))
	}
	f.events(ctx, t)
}

// TestSnapshotPages proves a snapshot larger than one page loses no call:
// the later pages and the stream after the first cursor cover every call.
func TestSnapshotPages(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	// Two calls share a start time, so the page position needs the request
	// ID too.
	var starts []forkclijournal.Start
	var fences []int64
	for i := range 3 {
		if i == 2 {
			f.clock.Advance(time.Second)
		}
		s := f.start(`{}`, false)
		claim, err := f.journal.Begin(ctx, s)
		require.NoError(t, err)
		starts = append(starts, s)
		fences = append(fences, claim.Fence)
	}

	for _, limit := range []int32{0, forkclijournal.MaxSnapshotLimit + 1, math.MaxInt32} {
		_, calls, next, err := f.journal.Snapshot(ctx, f.chat.ID, forkclijournal.Page{}, limit)
		require.Error(t, err, limit)
		require.Nil(t, calls)
		require.Nil(t, next)
	}

	cursor, first, next, err := f.journal.Snapshot(ctx, f.chat.ID, forkclijournal.Page{}, 2)
	require.NoError(t, err)
	require.Len(t, first, 2)
	require.NotNil(t, next)

	// A call of the first page finishes before the second page is read.
	i := indexOf(t, starts, first[0].Key)
	require.NoError(t, f.journal.Finish(ctx, first[0].Key, fences[i], completed(starts[i], "ok")))

	_, second, last, err := f.journal.Snapshot(ctx, f.chat.ID, *next, 2)
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.Nil(t, last)

	seen := map[uuid.UUID]bool{}
	for _, c := range append(first, second...) {
		require.False(t, seen[c.Key.RequestID], "a call shows on one page")
		seen[c.Key.RequestID] = true
	}
	for _, s := range starts {
		require.True(t, seen[s.Key.RequestID], "every call shows on a page")
	}
	events, _, err := f.journal.Events(ctx, f.chat.ID, cursor, 10)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, first[0].Key, events[0].Key)
	require.Equal(t, forkclitool.EventCompleted, events[0].State)
}

func indexOf(t *testing.T, starts []forkclijournal.Start, key forkclitool.JournalKey) int {
	t.Helper()
	for i, s := range starts {
		if s.Key == key {
			return i
		}
	}
	t.Fatalf("no start for %s", key.RequestID)
	return -1
}

// TestRead proves the snapshot and the event stream agree, that the stream
// resumes from a cursor, and that both hide secrets.
func TestRead(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	s := f.start(`{"name":"ws","api_key":"sk-secret"}`, false)
	claim, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	f.clock.Advance(time.Second)
	open := f.start(`{}`, true)
	_, err = f.journal.Begin(ctx, open)
	require.NoError(t, err)

	cursor, calls, _, err := f.journal.Snapshot(ctx, f.chat.ID, forkclijournal.Page{}, 10)
	require.NoError(t, err)
	require.EqualValues(t, 2, cursor)
	require.Len(t, calls, 2)
	require.Equal(t, s.Key, calls[0].Key)
	require.NotContains(t, string(calls[0].Input), "sk-secret")
	require.Nil(t, calls[0].Result, "an open call has no result")
	require.Nil(t, calls[0].FinishedAt)

	failure := forkclitool.NewError(forkclitool.ErrorToolFailed, "boom")
	result := completed(s, "ok")
	result.Status, result.Error = forkclitool.CallError, failure
	require.NoError(t, f.journal.Finish(ctx, s.Key, claim.Fence, result))
	_, err = f.journal.Deliver(ctx, s.Key)
	require.NoError(t, err)

	events, next, err := f.journal.Events(ctx, f.chat.ID, cursor, 10)
	require.NoError(t, err)
	require.EqualValues(t, 4, next)
	require.Len(t, events, 2)
	require.Equal(t, cursor+1, events[0].Cursor)
	require.Equal(t, next, events[1].Cursor)
	require.Equal(t, s.Key, events[0].Key)
	require.Equal(t, forkclitool.EventCompleted, events[0].State)
	require.Equal(t, forkclitool.ErrorToolFailed, events[0].Error.Code)
	require.Equal(t, forkclitool.EventDelivery, events[1].State)
	require.Equal(t, 1, events[1].Attempt)
	require.Equal(t, s.ToolID, events[1].ToolID)

	events, again, err := f.journal.Events(ctx, f.chat.ID, next, 10)
	require.NoError(t, err)
	require.Empty(t, events)
	require.Equal(t, next, again, "an empty read keeps the cursor")

	cursor, calls, _, err = f.journal.Snapshot(ctx, f.chat.ID, forkclijournal.Page{}, 10)
	require.NoError(t, err)
	require.Equal(t, next, cursor)
	require.NotNil(t, calls[0].Result)
	require.Equal(t, forkclitool.CallError, calls[0].Result.Status)
	require.Equal(t, 1, calls[0].Deliveries)
	require.NotNil(t, calls[0].FinishedAt)

	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	_, err = fdb.PurgeChatNestedCallPayloads(ctx, forkdb.PurgeChatNestedCallPayloadsParams{Before: f.clock.Now().Add(time.Hour), LimitCount: 10})
	require.NoError(t, err)
	_, calls, _, err = f.journal.Snapshot(ctx, f.chat.ID, forkclijournal.Page{}, 10)
	require.NoError(t, err)
	require.Nil(t, calls[0].Input, "the purge clears the input")
	require.Equal(t, forkclitool.CallError, calls[0].Result.Status, "a purged failure still reads as a failure")
	require.Equal(t, forkclitool.ErrorToolFailed, calls[0].Result.Error.Code)
	events, _, err = f.journal.Events(ctx, f.chat.ID, 0, 10)
	require.NoError(t, err)
	for _, e := range events {
		if e.Error != nil {
			require.NotContains(t, e.Error.Message, "boom")
		}
	}
}
