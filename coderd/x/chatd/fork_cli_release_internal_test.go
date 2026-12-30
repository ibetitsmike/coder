package chatd

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// forkCLIStopper wraps the control tool name. A run that hold picks waits
// for its context to end, as a long wait_agent does. Every other run
// returns at once.
type forkCLIStopper struct {
	name string
	// hold reports whether run n of input blocks, n counting from 1.
	hold    func(input string, n int) bool
	started chan string

	mu   sync.Mutex
	runs map[string]int
}

func newForkCLIStopper(name string, hold func(input string, n int) bool) *forkCLIStopper {
	return &forkCLIStopper{name: name, hold: hold, started: make(chan string, 8), runs: make(map[string]int)}
}

func (s *forkCLIStopper) wrap(tool fantasy.AgentTool) fantasy.AgentTool {
	if tool.Info().Name != s.name {
		return tool
	}
	return forkCLIStopperTool{AgentTool: tool, s: s}
}

// ran is how many times input ran.
func (s *forkCLIStopper) ran(input string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs[input]
}

// total is how many runs started.
func (s *forkCLIStopper) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, runs := range s.runs {
		n += runs
	}
	return n
}

type forkCLIStopperTool struct {
	fantasy.AgentTool
	s *forkCLIStopper
}

func (t forkCLIStopperTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	t.s.mu.Lock()
	t.s.runs[call.Input]++
	n := t.s.runs[call.Input]
	t.s.mu.Unlock()
	if t.s.hold(call.Input, n) {
		t.s.started <- call.Input
		<-ctx.Done()
		return fantasy.ToolResponse{}, ctx.Err()
	}
	return fantasy.NewTextResponse("ran " + call.Input), nil
}

// forkCLIStopConn is a parity connection whose first file read or process
// signal waits for its context to end. Later calls return at once.
type forkCLIStopConn struct {
	*forkCLIParityConn

	started chan string
	held    atomic.Bool
}

func newForkCLIStopConn() *forkCLIStopConn {
	return &forkCLIStopConn{forkCLIParityConn: &forkCLIParityConn{}, started: make(chan string, 8)}
}

func (c *forkCLIStopConn) hold(ctx context.Context, call string) error {
	if c.held.Swap(true) {
		return nil
	}
	c.started <- call
	<-ctx.Done()
	return ctx.Err()
}

func (c *forkCLIStopConn) ReadFileLines(ctx context.Context, path string, offset, limit int64, limits workspacesdk.ReadFileLinesLimits) (workspacesdk.ReadFileLinesResponse, error) {
	if err := c.hold(ctx, "read "+path); err != nil {
		c.record("read " + path)
		return workspacesdk.ReadFileLinesResponse{}, err
	}
	return c.forkCLIParityConn.ReadFileLines(ctx, path, offset, limit, limits)
}

func (c *forkCLIStopConn) SignalProcess(ctx context.Context, id, signal string) error {
	c.record("signal " + id + " " + signal)
	return c.hold(ctx, "signal "+id)
}

// stopped waits until the call of the chat's one journal row stopped:
// it ended, or its lease no longer holds.
func (f *forkCLIParkFixture) stopped(t *testing.T) forkdb.ChatNestedCall {
	t.Helper()
	var row forkdb.ChatNestedCall
	testutil.Eventually(f.ctx, t, func(context.Context) bool {
		rows := f.controlRows(t)
		if len(rows) != 1 {
			return false
		}
		row = rows[0]
		return forkclitool.EventState(row.State).Terminal() ||
			(row.LeaseExpiresAt.Valid && !row.LeaseExpiresAt.Time.After(time.Now()))
	}, testutil.IntervalFast)
	return row
}

// requireReleased checks that row is open for the next worker: no outcome,
// and a lease that no longer holds.
func requireForkCLIReleased(t *testing.T, row forkdb.ChatNestedCall) {
	t.Helper()
	require.False(t, forkclitool.EventState(row.State).Terminal(), row.State)
	require.True(t, row.ReplaySafe)
	require.True(t, row.LeaseExpiresAt.Valid)
	require.False(t, row.LeaseExpiresAt.Time.After(time.Now()))
}

// TestForkCLIReleaseWaitAgent stops the server while a literal
// `coder tool wait_agent` waits, as a deploy does. The call ends with no
// outcome and its lease released, the step commits nothing, and the next
// server runs the batch again: the wait runs again and completes, under a
// new fence. The stopped attempt gets no post hook.
func TestForkCLIReleaseWaitAgent(t *testing.T) {
	t.Parallel()
	child := uuid.New()
	wait := newForkCLIStopper(waitAgentToolName, func(_ string, n int) bool { return n == 1 })
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		steps:       [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool wait_agent --chat_id "+child.String())},
		wrapControl: wait.wrap,
	})
	testutil.RequireReceive(f.ctx, t, wait.started)
	f.stop(t)
	row := f.stopped(t)
	requireForkCLIReleased(t, row)
	require.Equal(t, forkCLIControlPauseToolID(waitAgentToolName), row.ToolID)
	require.Empty(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult), "the stopped step commits nothing")

	f.server = f.serve()
	f.wait(t, database.ChatStatusWaiting)
	require.Equal(t, 2, wait.total())
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	require.False(t, results[0].IsError, string(results[0].Result))
	require.Contains(t, string(results[0].Result), child.String())
	done := f.controlRows(t)
	require.Len(t, done, 1)
	require.Equal(t, string(forkclitool.EventCompleted), done[0].State)
	require.Greater(t, done[0].Fence, row.Fence)
	require.Len(t, f.streams(), 2)
	// The bash pre hook ran once, when the step was committed. The rerun
	// runs only the pre hook of wait_agent again.
	require.Equal(t, []string{
		forkCLIToolEvent(agenthooks.EventPreToolUse, chattool.ExecuteToolName),
		forkCLIToolEvent(agenthooks.EventPreToolUse, waitAgentToolName),
		forkCLIToolEvent(agenthooks.EventPreToolUse, waitAgentToolName),
		forkCLIToolEvent(agenthooks.EventPostToolUse, waitAgentToolName),
		forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName),
	}, f.toolEvents())
}

// TestForkCLIReleaseTwoWaits stops the server while the second of two
// waits in one step waits. The first completed, so the rerun replays it,
// and only the second runs again.
func TestForkCLIReleaseTwoWaits(t *testing.T) {
	t.Parallel()
	first, second := uuid.New(), uuid.New()
	wait := newForkCLIStopper(waitAgentToolName, func(input string, n int) bool {
		return n == 1 && strings.Contains(input, second.String())
	})
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{forkCLITwoCallStep(
			forkCLIBashStep(t, "coder tool wait_agent --chat_id "+first.String()),
			forkCLIBashStep(t, "coder tool wait_agent --chat_id "+second.String()),
		)},
		wrapControl: wait.wrap,
	})
	testutil.RequireReceive(f.ctx, t, wait.started)
	testutil.Eventually(f.ctx, t, func(context.Context) bool {
		for _, row := range f.controlRows(t) {
			if row.State == string(forkclitool.EventCompleted) {
				return true
			}
		}
		return false
	}, testutil.IntervalFast)
	f.stop(t)

	f.server = f.serve()
	f.wait(t, database.ChatStatusWaiting)
	require.Equal(t, 3, wait.total(), "the completed wait replays, the stopped one runs again")
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 2)
	for _, result := range results {
		require.False(t, result.IsError, string(result.Result))
	}
	rows := f.controlRows(t)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, string(forkclitool.EventCompleted), row.State)
	}
}

// TestForkCLIReleaseLiteralRead stops the server while a literal read_file
// reads, and the next server reads again.
func TestForkCLIReleaseLiteralRead(t *testing.T) {
	t.Parallel()
	conn := newForkCLIStopConn()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLILiteralRead)},
	})
	testutil.RequireReceive(f.ctx, t, conn.started)
	f.stop(t)
	requireForkCLIReleased(t, f.stopped(t))

	f.server = f.serve()
	f.wait(t, database.ChatStatusWaiting)
	got := f.literalResult(t)
	require.True(t, got.Success, got.Output)
	require.Contains(t, got.Output, "contents")
	require.Equal(t, []string{"read /tmp/a.txt", "read /tmp/a.txt"}, conn.recorded())
	require.Equal(t, string(forkclitool.EventCompleted), f.literalRow(t, forkCLIReadFileTool).State)
}

// TestForkCLIReleaseBeforeStart stops the server while the inner pre hook
// of wait_agent runs, before the wait started. The call stays open and
// the next server runs it once.
func TestForkCLIReleaseBeforeStart(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(release) }) }
	blocked := make(chan struct{}, 1)
	var held atomic.Bool
	wait := newForkCLIStopper(waitAgentToolName, func(string, int) bool { return false })
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		steps:       [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool wait_agent --chat_id "+uuid.NewString())},
		wrapControl: wait.wrap,
		respond: func(event forkCLIHookEvent) (int, string) {
			if event.ToolName == waitAgentToolName && !held.Swap(true) {
				blocked <- struct{}{}
				<-release
			}
			return http.StatusOK, "{}"
		},
	})
	t.Cleanup(open)
	testutil.RequireReceive(f.ctx, t, blocked)
	f.stop(t)
	open()
	requireForkCLIReleased(t, f.stopped(t))
	require.Zero(t, wait.total())

	f.server = f.serve()
	f.wait(t, database.ChatStatusWaiting)
	require.Equal(t, 1, wait.total())
	rows := f.controlRows(t)
	require.Len(t, rows, 1)
	require.Equal(t, string(forkclitool.EventCompleted), rows[0].State)
}

// TestForkCLIReleaseInterrupt interrupts the chat while wait_agent waits.
// An interrupt is no rerun, so the call ends and the bash call gets the
// interrupted result.
func TestForkCLIReleaseInterrupt(t *testing.T) {
	t.Parallel()
	wait := newForkCLIStopper(waitAgentToolName, func(_ string, n int) bool { return n == 1 })
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		steps:       [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool wait_agent --chat_id "+uuid.NewString())},
		wrapControl: wait.wrap,
	})
	testutil.RequireReceive(f.ctx, t, wait.started)
	_, _, err := f.server.InterruptChat(f.ctx, f.chat)
	require.NoError(t, err)
	f.wait(t, database.ChatStatusWaiting)
	row := f.stopped(t)
	require.True(t, forkclitool.EventState(row.State).Terminal(), row.State)
	require.NotEqual(t, string(forkclitool.EventCompleted), row.State)
	require.Equal(t, 1, wait.total())
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	require.Contains(t, string(results[0].Result), interruptedToolResultErrorMessage)
}

// TestForkCLIReleaseNotReplaySafe stops the server while a literal
// process_signal runs. The signal may have reached the process, so the
// call ends uncertain, and the next server replays it without a second
// signal.
func TestForkCLIReleaseNotReplaySafe(t *testing.T) {
	t.Parallel()
	conn := newForkCLIStopConn()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool process_signal --process_id p1 --signal kill")},
	})
	testutil.RequireReceive(f.ctx, t, conn.started)
	f.stop(t)
	row := f.stopped(t)
	require.False(t, row.ReplaySafe)
	require.Equal(t, string(forkclitool.EventUncertain), row.State)

	f.server = f.serve()
	f.wait(t, database.ChatStatusWaiting)
	require.Equal(t, []string{"signal p1 kill"}, conn.recorded())
	got := f.literalResult(t)
	require.False(t, got.Success, got.Output)
	require.Equal(t, string(forkclitool.EventUncertain), f.literalRow(t, "process_signal").State)
}

// TestForkCLIReleaseStopInterrupt stops the server while wait_agent waits,
// then interrupts the chat before the next server starts. No worker owns
// the chat, so the interrupt ends the turn at once and the next server
// runs nothing. The released call stays open until the sweep ends it
// uncertain.
func TestForkCLIReleaseStopInterrupt(t *testing.T) {
	t.Parallel()
	wait := newForkCLIStopper(waitAgentToolName, func(_ string, n int) bool { return n == 1 })
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		steps:       [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool wait_agent --chat_id "+uuid.NewString())},
		wrapControl: wait.wrap,
	})
	testutil.RequireReceive(f.ctx, t, wait.started)
	f.stop(t)
	row := f.stopped(t)
	requireForkCLIReleased(t, row)
	_, _, err := f.server.InterruptChat(f.ctx, f.chat)
	require.NoError(t, err)

	f.server = f.serve()
	f.wait(t, database.ChatStatusWaiting)
	require.Equal(t, 1, wait.total())
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	require.Contains(t, string(results[0].Result), interruptedToolResultErrorMessage)
	requireForkCLIReleased(t, f.controlRows(t)[0])

	ended, err := forkclijournal.New(f.store.db, quartz.NewReal(), forkclijournal.DefaultLease).
		Sweep(f.ctx, slogtest.Make(t, nil), 0, 0, 100)
	require.NoError(t, err)
	require.Equal(t, 1, ended)
	require.Equal(t, string(forkclitool.EventUncertain), f.controlRows(t)[0].State)
}

// TestForkTaskRerun checks which ends of a task attempt rerun its work.
func TestForkTaskRerun(t *testing.T) {
	t.Parallel()

	t.Run("Released", func(t *testing.T) {
		t.Parallel()
		parent, stop := context.WithCancel(context.Background())
		ctx, cancel := forkTaskContext(parent)
		defer cancel(nil)
		attempt := forkTaskAttemptContext(ctx)
		call, done := context.WithCancel(attempt)
		defer done()
		stop()
		<-call.Done()
		require.ErrorIs(t, context.Cause(ctx), errForkTaskReleased)
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.ErrorIs(t, context.Cause(ctx), context.Canceled)
		require.True(t, forkTaskRerun(call))
	})

	t.Run("NewState", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := forkTaskContext(context.Background())
		attempt := forkTaskAttemptContext(ctx)
		cancel(nil)
		require.Equal(t, context.Canceled, context.Cause(ctx))
		require.False(t, forkTaskRerun(attempt))
	})

	t.Run("Cause", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := forkTaskContext(context.Background())
		attempt := forkTaskAttemptContext(ctx)
		cancel(errForkTaskReleased)
		require.True(t, forkTaskRerun(attempt))
	})

	t.Run("AttemptTimeout", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := forkTaskContext(context.Background())
		defer cancel(nil)
		timed, done := context.WithTimeoutCause(ctx, time.Nanosecond, errTaskTimeout)
		defer done()
		attempt := forkTaskAttemptContext(timed)
		<-attempt.Done()
		require.True(t, forkTaskRerun(attempt))
	})

	t.Run("BelowAttempt", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := forkTaskContext(context.Background())
		defer cancel(nil)
		attempt := forkTaskAttemptContext(ctx)
		call, done := context.WithCancelCause(attempt)
		done(errForkTaskReleased)
		require.False(t, forkTaskRerun(call), "only the attempt's own end counts")
	})

	t.Run("NoAttempt", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(errForkTaskReleased)
		require.False(t, forkTaskRerun(ctx))
		require.True(t, errors.Is(context.Cause(ctx), context.Canceled))
	})
}
