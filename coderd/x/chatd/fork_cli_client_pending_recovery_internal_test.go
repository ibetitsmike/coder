package chatd

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3"
	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// forkCLIStreamLoop is a stream loop of the chat for viewer, with its logs
// in sink, that reads through dbauthz as chatd, as a stream does.
func (p forkCLICleanupDB) forkCLIStreamLoop(t *testing.T, chatID uuid.UUID, sink *testutil.FakeSink, viewer forkStreamViewer) *streamLoop {
	t.Helper()
	authzDB := dbauthz.New(p.db, rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, nil), nil)
	loop := newStreamLoop(p.reload(t, chatID), authzDB, sink.Logger(), 0, 0)
	loop.forkViewer = viewer
	return loop
}

// forkCLISync runs one sync of loop, as a stream does on a state update,
// and returns its events and whether it applied a new snapshot.
func forkCLISync(t *testing.T, loop *streamLoop) ([]codersdk.ChatStreamEvent, bool) {
	t.Helper()
	//nolint:gocritic // The stream loop reads as chatd.
	events, _, applied, err := loop.syncDB(dbauthz.AsChatd(testutil.Context(t, testutil.WaitShort)))
	require.NoError(t, err)
	return events, applied
}

func forkCLIEventsOf(events []codersdk.ChatStreamEvent, typ codersdk.ChatStreamEventType) []codersdk.ChatStreamEvent {
	var out []codersdk.ChatStreamEvent
	for _, e := range events {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

const forkCLIHiddenLog = "pending client call cannot be shown"

// TestForkCLIClientPendingRecoveryStream follows one open stream of the
// owner through a claim and the timeout of the claimed call. The claim
// bumps only the snapshot version, so the open stream applies it without a
// new action_required event and keeps the call it already showed. A stream
// that opens during the claim gets an action_required event with no call,
// and it marshals tool_calls as an empty list. The timeout records the
// error result, which the open stream receives as a message, and the chat
// runs again.
func TestForkCLIClientPendingRecoveryStream(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	owner := store.forkCLIViewer(t, store.user.ID, rbac.ScopeAll)
	c := store.cancelFixture(t)
	loop := store.forkCLIStreamLoop(t, c.chat.ID, testutil.NewFakeSink(t), owner)

	events, applied := forkCLISync(t, loop)
	require.True(t, applied)
	actions := forkCLIEventsOf(events, codersdk.ChatStreamEventTypeActionRequired)
	require.Len(t, actions, 1)
	require.Len(t, actions[0].ActionRequired.ToolCalls, 1)
	require.Equal(t, c.call.ToolCallID, actions[0].ActionRequired.ToolCalls[0].ToolCallID)

	c.claimed(t)

	events, applied = forkCLISync(t, loop)
	require.True(t, applied, "the claim bumps the snapshot version")
	require.Empty(t, forkCLIEventsOf(events, codersdk.ChatStreamEventTypeActionRequired))
	require.Empty(t, forkCLIEventsOf(events, codersdk.ChatStreamEventTypeStatus))
	require.Empty(t, forkCLIEventsOf(events, codersdk.ChatStreamEventTypeMessage))

	sink := testutil.NewFakeSink(t)
	fresh := store.forkCLIStreamActionRequired(t, c.chat.ID, sink, owner)
	require.Empty(t, fresh.ToolCalls)
	require.Zero(t, fresh.AssistantMessageID)
	raw, err := json.Marshal(fresh)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"tool_calls":[]`)
	logged := sink.Entries(func(e slog.SinkEntry) bool { return e.Message == forkCLIHiddenLog })
	require.Len(t, logged, 1)
	require.Equal(t, slog.LevelInfo, logged[0].Level)

	c.expire(t)
	require.NoError(t, c.timeout(t))
	c.requireCanceled(t, "Tool execution timed out")

	events, applied = forkCLISync(t, loop)
	require.True(t, applied)
	require.Empty(t, forkCLIEventsOf(events, codersdk.ChatStreamEventTypeActionRequired))
	var results []codersdk.ChatMessagePart
	for _, e := range forkCLIEventsOf(events, codersdk.ChatStreamEventTypeMessage) {
		require.NotNil(t, e.Message)
		for _, part := range e.Message.Content {
			if part.Type == codersdk.ChatMessagePartTypeToolResult {
				results = append(results, part)
			}
		}
	}
	require.Len(t, results, 1)
	require.Equal(t, c.call.ToolCallID, results[0].ToolCallID)
	require.True(t, results[0].IsError)
	statuses := forkCLIEventsOf(events, codersdk.ChatStreamEventTypeStatus)
	require.Len(t, statuses, 1)
	require.Equal(t, codersdk.ChatStatusRunning, statuses[0].Status.Status)
}

// TestForkCLIClientPendingRecoveryRestart rebuilds what a restarted
// process builds from the database: a new task starter with its own clock
// that runs the requires action timeout again, a new stream loop and a new
// server for the submission. They share the database with the parked chat
// and run in this process, so this is not a process kill. The new timeout
// task waits for the stored deadline and changes nothing before it. An
// unclaimed call is still shown and completes once through the new server,
// and the task then exits. A claimed call stays claimed until the deadline,
// is shown to no one, and the timeout then cancels it without running a
// hook again.
func TestForkCLIClientPendingRecoveryRestart(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	owner := store.forkCLIViewer(t, store.user.ID, rbac.ScopeAll)

	// restart starts the timeout of the chat on a new starter and returns
	// once it waits for the deadline, with the trapped timer call and the
	// result of the task.
	restart := func(t *testing.T, ctx context.Context, c forkCLICancelFixture) (*quartz.Mock, *quartz.Call, <-chan error) {
		t.Helper()
		clock := quartz.NewMock(t)
		clock.Set(time.Now())
		trap := clock.Trap().NewTimer("chatworker", "requires-action-timeout")
		t.Cleanup(trap.Close)
		f := &workerTestFixture{db: store.db, pubsub: newRecordingPubsub(store.ps), user: store.user, org: store.org, model: store.model}
		starter := newTestTaskStarterWithClock(t, f, newTaskSideEffectRecorder(), clock)
		input := c.timeoutInput(t)
		done := make(chan error, 1)
		go func() { done <- starter.StartRequiresActionTimeout(ctx, input) }()
		call := trap.MustWait(ctx)
		require.Positive(t, call.Duration)
		return clock, call, done
	}
	// deadline releases the trapped timer and advances the clock to it, one
	// event at a time, since the starter also runs a 15s cleanup ticker.
	deadline := func(t *testing.T, ctx context.Context, clock *quartz.Mock, call *quartz.Call) {
		t.Helper()
		call.MustRelease(ctx)
		for remaining := call.Duration; remaining > 0; {
			d, w := clock.AdvanceNext()
			w.MustWait(ctx)
			remaining -= d
		}
	}

	t.Run("Unclaimed", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c := store.cancelFixture(t)
		before := store.reload(t, c.chat.ID)
		clock, call, done := restart(t, ctx, c)

		event := store.forkCLIStreamActionRequired(t, c.chat.ID, testutil.NewFakeSink(t), owner)
		require.Len(t, event.ToolCalls, 1)
		require.Equal(t, c.call.ToolCallID, event.ToolCalls[0].ToolCallID)
		require.Equal(t, c.msg.ID, event.AssistantMessageID)
		hooks, consumer := forkCLINoticeHooks(t)
		s := newForkCLISubmitServer(t, store, hooks)
		require.NoError(t, s.submitFor(t, c, &c.msg.ID))
		requireForkCLIClientPostToolUse(t, consumer, c.call.ToolCallID)
		c.requireCompleted(t, store, before, `"done"`, false)

		deadline(t, ctx, clock, call)
		require.ErrorIs(t, testutil.TryReceive(ctx, t, done), errTaskExpectedExit)
		c.requireCompleted(t, store, before, `"done"`, false)
		requireForkCLIClientPostToolUse(t, consumer, c.call.ToolCallID)
	})
	t.Run("Claimed", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c := store.cancelFixture(t)
		_, claimID := c.claimed(t)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)
		require.Equal(t, claimID, wantPending.marker.PostClaimID.UUID)
		clock, call, done := restart(t, ctx, c)

		c.requireUnchanged(t, want, wantPending)
		event := store.forkCLIStreamActionRequired(t, c.chat.ID, testutil.NewFakeSink(t), owner)
		require.Empty(t, event.ToolCalls)

		c.expire(t)
		deadline(t, ctx, clock, call)
		require.NoError(t, testutil.TryReceive(ctx, t, done))
		c.requireCanceled(t, "Tool execution timed out")
	})
}

// TestForkCLIClientPendingRecoveryArchive archives a parked chat through
// ArchiveChat. With fork-nested-subagents off the archive is refused, as
// upstream refuses an active chat, and the call stays parked. With it on
// the archive first interrupts the chat, which cancels the call, waits for
// the worker, here simulated, to finish the interruption, and archives.
// A submission whose hooks run during the archive then fails with
// ErrChatArchived and records nothing of its own.
func TestForkCLIClientPendingRecoveryArchive(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	nested := withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkNestedSubagents})

	// finishWorker plays the worker that owns the chat: once the archive
	// moves the chat to interrupting, it finishes the interruption.
	finishWorker := func(ctx context.Context, t *testing.T, chatID uuid.UUID) <-chan error {
		done := make(chan error, 1)
		go func() {
			testutil.Eventually(ctx, t, func(ctx context.Context) bool {
				got, err := store.db.GetChatByID(ctx, chatID)
				return err == nil && got.Status == database.ChatStatusInterrupting
			}, testutil.IntervalFast)
			_, err := chatstate.NewChatMachine(store.db, store.ps, chatID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
				_, err := tx.FinishInterruption(chatstate.FinishInterruptionInput{})
				return err
			})
			done <- err
		}()
		return done
	}
	// requireArchived fails unless the chat is archived and waiting with
	// one interrupt result for the call and no row and no marker.
	requireArchived := func(t *testing.T, c forkCLICancelFixture) {
		t.Helper()
		chat := store.reload(t, c.chat.ID)
		require.True(t, chat.Archived)
		require.Equal(t, database.ChatStatusWaiting, chat.Status)
		results := store.results(t, c.chat.ID)
		require.Len(t, results, 1)
		require.Equal(t, c.call.ToolCallID, results[0].ToolCallID)
		require.True(t, results[0].IsError)
		require.JSONEq(t, `"Tool execution interrupted by user"`, string(results[0].Result))
		require.Zero(t, store.rows(t, c.chat.ID))
		require.Zero(t, store.markers(t, c.chat.ID))
		require.Len(t, c.f.consumer.recorded(), 1)
		requireForkCLINoneRan(t, c.f.tools)
	}

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c := store.cancelFixture(t)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)
		server := newInternalTestServer(t, store.db, store.ps, withInternalTestServerExperiments(upstreamExperimentsKnown()))

		err := server.ArchiveChat(ctx, want)

		require.ErrorIs(t, err, chatstate.ErrTransitionNotAllowed)
		c.requireUnchanged(t, want, wantPending)
	})
	t.Run("Parked", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c := store.cancelFixture(t)
		server := newInternalTestServer(t, store.db, store.ps, nested)
		worker := finishWorker(ctx, t, c.chat.ID)

		require.NoError(t, server.ArchiveChat(ctx, store.reload(t, c.chat.ID)))

		require.NoError(t, testutil.TryReceive(ctx, t, worker))
		requireArchived(t, c)
	})
	t.Run("DuringHooks", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c := store.cancelFixture(t)
		hooks, consumer, entered, release := forkCLIBlockingHooks(t)
		s := newForkCLISubmitServer(t, store, hooks)
		submitted := make(chan error, 1)
		go func() { submitted <- s.submitFor(t, c, &c.msg.ID) }()
		testutil.TryReceive(ctx, t, entered)
		server := newInternalTestServer(t, store.db, store.ps, nested)
		worker := finishWorker(ctx, t, c.chat.ID)

		require.NoError(t, server.ArchiveChat(ctx, store.reload(t, c.chat.ID)))
		require.NoError(t, testutil.TryReceive(ctx, t, worker))
		release()
		err := testutil.TryReceive(ctx, t, submitted)

		require.ErrorIs(t, err, ErrChatArchived)
		requireForkCLIClientPostToolUse(t, consumer, c.call.ToolCallID)
		requireArchived(t, c)
		require.Empty(t, forkCLIHookNotices(t, store, c.chat.ID))
		s.requireNoLeak(t, err, forkCLIPrivateArg, "notice")
	})
}

// TestForkCLIClientPendingRecoveryMismatch runs the requires action timeout
// of a chat whose row names another call under the retry wrapper of the
// worker. The cancel fails with ErrInvalidState, which the wrapper retries
// with a warning, backing off from 100ms to 5s, until its context ends.
// Nothing is written, the chat stays in requires_action and an interrupt
// fails the same way. An edit of the message before the call clears it.
func TestForkCLIClientPendingRecoveryMismatch(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	c, user := store.userFixture(t, store.dynamicChat)
	store.replaceRow(t, store.exactRow(t, c.forkCLIEnterFixture), func(p *forkdb.InsertChatClientPendingCallParams) {
		p.ProviderCallID = "call_else"
	})
	c.expire(t)
	want := store.reload(t, c.chat.ID)
	wantPending := store.pendingState(t, c.msg)
	input := c.timeoutInput(t)

	clock := quartz.NewMock(t)
	trap := clock.Trap().NewTimer("chatworker", "task-retry-"+string(taskKindRequiresActionTimeout))
	defer trap.Close()
	sink := testutil.NewFakeSink(t)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runTaskWithRetry(runCtx, retryWrapperOptions{clock: clock, logger: sink.Logger()},
			taskKindRequiresActionTimeout, retryWrapperTaskInfo{ChatID: c.chat.ID},
			func(ctx context.Context) error { return c.starter.StartRequiresActionTimeout(ctx, input) })
	}()
	delays := []time.Duration{
		100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond,
		1600 * time.Millisecond, 3200 * time.Millisecond, 5 * time.Second, 5 * time.Second,
	}
	for _, delay := range delays {
		call := trap.MustWait(ctx)
		require.Equal(t, delay, call.Duration)
		call.MustRelease(ctx)
		clock.Advance(delay).MustWait(ctx)
	}
	call := trap.MustWait(ctx)
	require.Equal(t, 5*time.Second, call.Duration)
	cancel()
	call.MustRelease(ctx)
	require.NoError(t, testutil.TryReceive(ctx, t, done))

	entries := entriesWithMessage(sink, "chatworker task retrying")
	require.Len(t, entries, len(delays)+1)
	for i, e := range entries {
		require.Equal(t, slog.LevelWarn, e.Level)
		require.Equal(t, string(taskKindRequiresActionTimeout), sinkFieldValue(t, e.Fields, "task_kind"))
		require.Contains(t, sinkFieldValue(t, e.Fields, "error"), "the pending client row does not match its call")
		require.NotContains(t, sinkFieldValue(t, e.Fields, "error"), forkCLIPrivateArg)
		if i < len(delays) {
			require.Equal(t, delays[i].String(), sinkFieldValue(t, e.Fields, "delay"))
		}
	}
	c.requireUnchanged(t, want, wantPending)

	_, err := c.interrupt(t)
	require.ErrorIs(t, err, chatstate.ErrInvalidState)
	c.requireUnchanged(t, want, wantPending)

	require.NoError(t, store.edit(t, user))
	require.Equal(t, database.ChatStatusRunning, store.reload(t, c.chat.ID).Status)
	c.requireDropped(t, store, 0)
}
