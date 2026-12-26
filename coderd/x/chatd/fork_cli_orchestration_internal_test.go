package chatd

// This file is fork code: it drives the real orchestration tools of a root
// chat through bash calls of coder tool, the dispatcher and the journal, and
// tests what a script sees when a spawn is refused, a wait times out or is
// interrupted, and a child is interrupted.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

const forkCLISpawnCommand = `coder tool spawn_agent --json '{"type":"general","prompt":"do the work"}'`

// forkCLIOrchestration is a root chat whose bash calls run coder tool on its
// real subagent and fork tools. No worker runs, so a spawned child stays
// pending until a test sets its status.
type forkCLIOrchestration struct {
	nestedSubagentsFixture
	jf    forkCLIJournalFixture
	tools []fantasy.AgentTool
	d     *forkCLIDispatcher
	owner uuid.UUID
}

func newForkCLIOrchestration(t *testing.T, limits Limits, opts ...internalTestServerOpt) forkCLIOrchestration {
	t.Helper()
	f := newNestedSubagentsFixture(t, codersdk.Experiments{codersdk.ExperimentForkNestedSubagents}, limits, opts...)
	ctx := chatdTestContext(t)
	tools, err := f.server.subagentTools(ctx, func() database.Chat { return f.root }, f.root.LastModelConfigID)
	require.NoError(t, err)
	tools, err = f.server.appendForkTools(ctx, tools, f.root, f.root.LastModelConfigID)
	require.NoError(t, err)
	return newForkCLIOrchestrationOn(ctx, t, f, tools)
}

// newForkCLIOrchestrationOn runs the bash calls of f.root on tools.
func newForkCLIOrchestrationOn(ctx context.Context, t *testing.T, f nestedSubagentsFixture, tools []fantasy.AgentTool) forkCLIOrchestration {
	return newForkCLIOrchestrationOnWithJournal(ctx, t, f, tools, newForkCLIRerunJournal(ctx, t, f.db, f.root))
}

// newForkCLIOrchestrationOnWithJournal is newForkCLIOrchestrationOn with a
// journal fixture the test built, so a test can stamp chat state before the
// calls run.
func newForkCLIOrchestrationOnWithJournal(ctx context.Context, t *testing.T, f nestedSubagentsFixture, tools []fantasy.AgentTool, jf forkCLIJournalFixture) forkCLIOrchestration {
	t.Helper()
	hooks, _ := newForkCLIHookTrigger(t, nil)
	d := newForkCLITestDispatcher(t, hooks, tools...)
	d.Env.Chat = f.root
	d.Scope.ActorID, d.Scope.OrganizationID, d.Scope.ChatID = f.root.OwnerID, f.root.OrganizationID, f.root.ID
	return forkCLIOrchestration{
		nestedSubagentsFixture: f,
		jf:                     jf,
		tools:                  tools,
		d:                      d,
		owner:                  uuid.New(),
	}
}

// run runs command as the bash call id of the worker owner, whose journal
// clock is clock, on d.
func (o forkCLIOrchestration) run(ctx context.Context, t *testing.T, d *forkCLIDispatcher, clock *quartz.Mock, owner uuid.UUID, id, command string) forkCLIOutcome {
	t.Helper()
	toolCallID := chattool.ToolCallID(o.root.ID, o.jf.msg.ID, id)
	d.ToolCallContext = func(ctx context.Context, _ fantasy.ToolCallContent) context.Context {
		return workspacesdk.WithToolCallID(ctx, toolCallID)
	}
	scope := o.jf.scope(t)
	scope.Key.ProviderCallID, scope.Owner, scope.Clock = id, owner, clock
	return d.control(ctx, forkCLIControlCall{
		Shell:      forkCLIShellDetached,
		Call:       fantasy.ToolCallContent{ToolCallID: id, ToolName: forkCLIBashToolName, Input: forkCLIShellJSON(t, command)},
		Journal:    scope,
		ReplaySafe: o.server.forkCLIReplaySafe(o.root),
	})
}

// call runs command as the bash call id of one worker and maps the result
// to the status the step gives it.
func (o forkCLIOrchestration) call(ctx context.Context, t *testing.T, id, command string) forkCLIOutcome {
	t.Helper()
	out := o.run(ctx, t, o.d, o.jf.clock, o.owner, id, command)
	out.Result = forkCLIControlStatus(out.Result)
	return out
}

// spawn spawns a child and returns it.
func (o forkCLIOrchestration) spawn(ctx context.Context, t *testing.T, id string) database.Chat {
	t.Helper()
	child, err := o.db.GetChatByID(ctx, uuid.MustParse(forkCLIChildOf(t, o.call(ctx, t, id, forkCLISpawnCommand))))
	require.NoError(t, err)
	return child
}

// forkCLIChildOf returns the chat_id of a completed result.
func forkCLIChildOf(t *testing.T, out forkCLIOutcome) string {
	t.Helper()
	res := forkCLIResultJSON(t, out)
	id, _ := res["chat_id"].(string)
	require.NotEmpty(t, id, "the result names no child: %+v", out.Result.Content)
	return id
}

// forkCLIResultJSON returns the JSON object of a completed result.
func forkCLIResultJSON(t *testing.T, out forkCLIOutcome) map[string]any {
	t.Helper()
	require.NoError(t, out.Err)
	require.Equal(t, forkclitool.CallCompleted, out.Result.Status, out.Result.Error)
	for _, part := range out.Result.Content {
		raw := part.JSON
		if len(raw) == 0 {
			raw = json.RawMessage(part.Text)
		}
		var res map[string]any
		if json.Unmarshal(raw, &res) == nil {
			return res
		}
	}
	require.FailNow(t, "the result has no JSON object", "%+v", out.Result.Content)
	return nil
}

func forkCLIWaitTimeoutCommand(child uuid.UUID, seconds int) string {
	return fmt.Sprintf(`coder tool wait_agent --json '{"chat_id":%q,"timeout_seconds":%d}'`, child.String(), seconds)
}

// trapAwait traps the timer and the poll ticker of the next wait for a
// child on clock and releases them once the wait started them.
func trapAwait(ctx context.Context, t *testing.T, clock *quartz.Mock, wait func()) {
	t.Helper()
	timer := clock.Trap().NewTimer("chatd", "subagent_await")
	defer timer.Close()
	ticker := clock.Trap().NewTicker("chatd", "subagent_poll")
	defer ticker.Close()
	go wait()
	timer.MustWait(ctx).MustRelease(ctx)
	ticker.MustWait(ctx).MustRelease(ctx)
}

func TestForkCLIOrchestration(t *testing.T) {
	t.Parallel()

	t.Run("SpawnOverLimit", func(t *testing.T) {
		t.Parallel()
		o := newForkCLIOrchestration(t, Limits{Fork: ForkLimits{MaxLiveSubagentsPerFamily: 1}})
		ctx := chatdTestContext(t)
		o.spawn(ctx, t, "call_spawn_a")

		out := o.call(ctx, t, "call_spawn_b", forkCLISpawnCommand)
		requireForkCLIFailed(t, out, forkclitool.ErrorToolFailed, "cannot create a child agent: this chat family has 1 live subagents and the maximum is 1")
		children, err := o.db.GetChildChatsByParentIDs(ctx, database.GetChildChatsByParentIDsParams{ParentIds: []uuid.UUID{o.root.ID}})
		require.NoError(t, err)
		require.Len(t, children, 1, "the refused spawn creates no child")
	})

	t.Run("WaitTimesOut", func(t *testing.T) {
		t.Parallel()
		clock := quartz.NewMock(t)
		o := newForkCLIOrchestration(t, Limits{}, withInternalTestServerClock(clock))
		ctx := chatdTestContext(t)
		child := o.spawn(ctx, t, "call_spawn")
		o.setStatus(t, child, database.ChatStatusRunning, uuid.NullUUID{})

		done := make(chan forkCLIOutcome, 1)
		trapAwait(ctx, t, clock, func() {
			done <- o.call(ctx, t, "call_wait", forkCLIWaitTimeoutCommand(child.ID, 10))
		})
		for range 2 {
			clock.Advance(subagentAwaitFallbackPoll).MustWait(ctx)
		}
		out := testutil.TryReceive(ctx, t, done)
		res := forkCLIResultJSON(t, out)
		require.Equal(t, true, res["timed_out"])
		require.Equal(t, string(database.ChatStatusRunning), res["status"])
		o.requireStatus(t, database.ChatStatusRunning, child)
	})

	t.Run("InterruptRunningChild", func(t *testing.T) {
		t.Parallel()
		o := newForkCLIOrchestration(t, Limits{})
		ctx := chatdTestContext(t)
		child := o.spawn(ctx, t, "call_spawn")
		o.setStatus(t, child, database.ChatStatusRunning, uuid.NullUUID{})

		out := o.call(ctx, t, "call_interrupt", "coder tool interrupt_agent --chat_id "+child.ID.String())
		res := forkCLIResultJSON(t, out)
		require.Equal(t, true, res["interrupted"])
		got, err := o.db.GetChatByID(ctx, child.ID)
		require.NoError(t, err)
		require.Equal(t, database.ChatStatusWaiting, got.Status, "no worker owns the child, so the interrupt finishes at once")
		require.Equal(t, string(got.Status), res["status"])
	})

	t.Run("InterruptedWaitEndsOnlyTheWait", func(t *testing.T) {
		t.Parallel()
		clock := quartz.NewMock(t)
		o := newForkCLIOrchestration(t, Limits{}, withInternalTestServerClock(clock))
		ctx := chatdTestContext(t)
		a, b := o.spawn(ctx, t, "call_spawn_a"), o.spawn(ctx, t, "call_spawn_b")
		o.setStatus(t, a, database.ChatStatusRunning, uuid.NullUUID{})
		o.setStatus(t, b, database.ChatStatusRunning, uuid.NullUUID{})

		waitCtx, interrupt := context.WithCancel(ctx)
		defer interrupt()
		done := make(chan forkCLIOutcome, 1)
		trapAwait(ctx, t, clock, func() {
			done <- o.call(waitCtx, t, "call_wait", forkCLIWaitCommand(a.ID))
		})
		interrupt()
		out := testutil.TryReceive(ctx, t, done)
		requireForkCLIFailed(t, out, forkclitool.ErrorUncertain, "the call was canceled after it started")
		o.requireStatus(t, database.ChatStatusRunning, a, b)

		// The children never saw the wait end, so a new wait still
		// collects the child once it finishes.
		o.setStatus(t, a, database.ChatStatusWaiting, uuid.NullUUID{})
		res := forkCLIResultJSON(t, o.call(ctx, t, "call_wait_again", forkCLIWaitCommand(a.ID)))
		require.Equal(t, string(database.ChatStatusWaiting), res["status"])
		o.requireStatus(t, database.ChatStatusRunning, b)
	})

	t.Run("AwaitInterruptedRun", func(t *testing.T) {
		t.Parallel()
		f := newForkWorkflowFixture(t)
		ctx := chatdTestContext(t)
		parent := f.parentStatus(ctx, t, database.ChatStatusRunning)
		run := f.start(ctx, t, parent, runWorkflowArgs{Script: "def main(args):\n    return agent(\"Never reports.\")\n"})

		// The server is lost, and the next one marks the run interrupted.
		restarted := f.restartWorkflowServer(t)
		fdb := forkWorkflowDB(t, f.db)
		testutil.Eventually(ctx, t, func(context.Context) bool {
			return journalRunStatus(ctx, t, fdb, run.id) == workflowStatusInterrupted
		}, testutil.IntervalFast)

		o := newForkCLIOrchestrationOn(ctx, t,
			nestedSubagentsFixture{server: restarted.server, db: f.db, root: parent},
			restarted.server.forkWorkflowTools(ctx, parent, f.model.ID, nil))
		out := o.call(ctx, t, "call_await", fmt.Sprintf(`coder tool await_workflow --json '{"run_id":%q,"wait_seconds":0}'`, run.id))
		requireForkCLIFailed(t, out, forkclitool.ErrorToolFailed, run.id.String())
		require.Contains(t, out.Result.Error.Message, `"status":"interrupted"`)
	})
}

// requireForkCLIFailed requires a failed result with code whose message
// holds text. bash exits with the exit code of the result.
func requireForkCLIFailed(t *testing.T, out forkCLIOutcome, code forkclitool.ErrorCode, text string) {
	t.Helper()
	require.NoError(t, out.Err)
	require.NotEqual(t, forkclitool.CallCompleted, out.Result.Status)
	require.NotNil(t, out.Result.Error)
	require.Equal(t, code, out.Result.Error.Code, out.Result.Error.Message)
	require.Equal(t, forkclitool.ExitToolError, out.Result.Error.ExitCode)
	require.Contains(t, out.Result.Error.Message, text)
}
