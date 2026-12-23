package chatd

// This file is fork code: it tests that a lost replay safe call of the
// Bash CLI journal runs again under the same tool call ID after a restart,
// and that spawn_agent, Task and run_workflow then return what the first
// run created instead of creating it again.

import (
	"context"
	"encoding/json"
	"sort"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// newForkCLIRerunJournal returns a journal fixture for the bash calls of
// chat in db. Its clock starts at the current time, so the sweep of a test
// server, which reads the real clock, finds no lease of it expired.
func newForkCLIRerunJournal(ctx context.Context, t *testing.T, db database.Store, chat database.Chat) forkCLIJournalFixture {
	t.Helper()
	clock := quartz.NewMock(t)
	clock.Set(time.Now()).MustWait(ctx)
	return forkCLIJournalFixture{
		db:          db,
		clock:       clock,
		journal:     forkclijournal.New(db, clock, forkCLIJournalLease),
		chat:        chat,
		msg:         dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant}),
		agentID:     uuid.New(),
		workspaceID: uuid.New(),
	}
}

// forkCLIRerun drives one replay safe call of tool through the journal of
// f: a first run that a lost worker abandons, and a rerun by a new worker
// once the lease expired. run runs the tool with ctx and returns the ID of
// what it created.
type forkCLIRerun struct {
	f    forkCLIJournalFixture
	inv  forkCLIInvocation
	kind string
}

func newForkCLIRerun(f forkCLIJournalFixture, toolName, kind string) forkCLIRerun {
	return forkCLIRerun{
		f:    f,
		inv:  forkCLIInvocation{RequestID: uuid.New(), ToolID: "builtin:" + toolName, Input: []byte(`{}`)},
		kind: kind,
	}
}

// first claims the call as a worker that is then lost: it runs the tool
// and never finishes the call. It returns what the tool created.
func (r forkCLIRerun) first(ctx context.Context, t *testing.T, run func(ctx context.Context) string) string {
	t.Helper()
	scope := r.f.bound(t)
	scope.replaySafe = true
	start := scope.start(r.inv)
	claimed, err := scope.journal.Begin(ctx, start)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Dispatch, claimed.Decision)
	claim := &forkCLIJournalClaim{scope: scope, inv: r.inv, key: start.Key, fence: claimed.Fence, parent: ctx}
	id := run(claim.withAssociate(ctx))
	r.requireAssociated(ctx, t, id, string(forkclitool.EventAssociated))
	return id
}

// rerun expires the lease of the lost call and runs it again as a new
// worker. The journal dispatches it instead of reconciling it, although
// the first run recorded what it created.
func (r forkCLIRerun) rerun(ctx context.Context, t *testing.T, run func(ctx context.Context) string) string {
	t.Helper()
	r.f.clock.Advance(forkCLIJournalLease + time.Second).MustWait(ctx)
	scope := r.f.bound(t)
	scope.replaySafe = true
	claim, final, _ := scope.begin(ctx, r.inv)
	require.Nil(t, final, "a lost replay safe call runs again")
	id := run(claim.ctx)
	claim.finish(forkCLIJournalResult(r.inv, forkclitool.CallCompleted, nil), nil)
	r.requireAssociated(ctx, t, id, string(forkclitool.EventCompleted))
	return id
}

// requireAssociated checks that the row of the call is in state and holds
// one association, with id.
func (r forkCLIRerun) requireAssociated(ctx context.Context, t *testing.T, id, state string) {
	t.Helper()
	row, ok := r.f.row(ctx, t, r.inv.RequestID)
	require.True(t, ok)
	require.True(t, row.ReplaySafe)
	require.Equal(t, state, row.State)
	require.Equal(t, []forkclitool.Association{{Kind: r.kind, ID: id}}, forkCLIRowAssociations(t, row))
}

// TestForkCLIRerunSpawnAgent reruns a lost spawn_agent call. The rerun
// returns the child the first run created and creates no other.
func TestForkCLIRerunSpawnAgent(t *testing.T) {
	t.Parallel()
	f := newNestedSubagentsFixture(t, codersdk.Experiments{codersdk.ExperimentForkNestedSubagents}, Limits{})
	ctx := chatdTestContext(t)
	tools, err := f.server.subagentTools(ctx, func() database.Chat { return f.root }, f.root.LastModelConfigID)
	require.NoError(t, err)
	tools, err = f.server.appendForkTools(ctx, tools, f.root, f.root.LastModelConfigID)
	require.NoError(t, err)
	require.True(t, f.server.forkCLIReplaySafe(f.root)(forkCLICatalogEntry{Name: spawnAgentToolName, Source: forkCLISourceBuiltin}))

	callID := uuid.New()
	spawn := func(ctx context.Context) string {
		resp, err := findToolByName(tools, spawnAgentToolName).Run(workspacesdk.WithToolCallID(ctx, callID),
			fantasy.ToolCall{Input: `{"type":"general","prompt":"do the work"}`})
		require.NoError(t, err)
		id, ok := requireToolResponseMap(t, resp, false)["chat_id"].(string)
		require.True(t, ok, resp.Content)
		return id
	}
	r := newForkCLIRerun(newForkCLIRerunJournal(ctx, t, f.db, f.root), spawnAgentToolName, forkCLIAssociationChat)
	first := r.first(ctx, t, spawn)
	require.Equal(t, first, r.rerun(ctx, t, spawn), "the rerun returns the first child")
	children, err := f.db.GetChildChatsByParentIDs(ctx, database.GetChildChatsByParentIDsParams{ParentIds: []uuid.UUID{f.root.ID}})
	require.NoError(t, err)
	require.Len(t, children, 1)
}

// TestForkCLIRerunTask reruns a lost Task call with fork-nested-subagents
// off. The fork-task-tool experiment alone keeps the call replay safe, and
// the rerun returns the child the first run created.
func TestForkCLIRerunTask(t *testing.T) {
	t.Parallel()
	f := newTaskFixture(t, codersdk.Experiments{codersdk.ExperimentForkTaskTool})
	ctx, span := trace.NewNoopTracerProvider().Tracer("fork_cli_rerun_test").Start(chatdTestContext(t), "task-call")
	defer span.End()
	require.False(t, f.server.nestedSubagentsEnabled())
	require.True(t, f.server.forkCLIReplaySafe(f.root)(forkCLICatalogEntry{Name: spawnAgentToolName, Source: forkCLISourceBuiltin}))

	tool := f.taskTool(t, f.root)
	callID := uuid.New()
	input, err := json.Marshal(map[string]any{"prompt": "do the work", "run_in_background": true})
	require.NoError(t, err)
	task := func(ctx context.Context) string {
		resp, err := tool.Run(workspacesdk.WithToolCallID(ctx, callID), fantasy.ToolCall{
			ID:    uuid.NewString(),
			Name:  taskToolName,
			Input: string(input),
		})
		require.NoError(t, err)
		return requireSpawnAgentChildChatID(t, resp).String()
	}
	r := newForkCLIRerun(newForkCLIRerunJournal(ctx, t, f.db, f.root), taskToolName, forkCLIAssociationChat)
	first := r.first(ctx, t, task)
	require.Equal(t, first, r.rerun(ctx, t, task), "the rerun returns the first child")
	require.Equal(t, 1, f.childCount(t, f.root))
}

// TestForkCLIRerunWorkflow reruns a lost run_workflow call after a restart
// of the server. The rerun resumes the run the first call started instead
// of starting another.
func TestForkCLIRerunWorkflow(t *testing.T) {
	t.Parallel()
	f := newForkWorkflowFixture(t)
	ctx := chatdTestContext(t)
	parent := f.parentStatus(ctx, t, database.ChatStatusRunning)
	callID := uuid.New()
	input, err := json.Marshal(runWorkflowArgs{Script: "def main(args):\n    return agent(\"Never reports.\")\n"})
	require.NoError(t, err)
	start := func(server *Server) func(ctx context.Context) string {
		return func(ctx context.Context) string {
			tools := server.forkWorkflowTools(ctx, parent, f.model.ID, nil)
			resp, err := tools[0].Run(workspacesdk.WithToolCallID(ctx, callID), fantasy.ToolCall{Input: string(input)})
			require.NoError(t, err)
			require.False(t, resp.IsError, resp.Content)
			var out runWorkflowResult
			require.NoError(t, json.Unmarshal([]byte(resp.Content), &out))
			require.Equal(t, workflowStatusRunning, out.Status)
			return out.RunID
		}
	}

	r := newForkCLIRerun(newForkCLIRerunJournal(ctx, t, f.db, parent), runWorkflowToolName, forkCLIAssociationWorkflowRun)
	first := r.first(ctx, t, start(f.server))

	restarted := f.restartWorkflowServer(t)
	fdb := forkWorkflowDB(t, f.db)
	runID := uuid.MustParse(first)
	testutil.Eventually(ctx, t, func(context.Context) bool {
		return journalRunStatus(ctx, t, fdb, runID) == workflowStatusInterrupted
	}, testutil.IntervalFast)

	require.Equal(t, first, r.rerun(ctx, t, start(restarted.server)), "the rerun resumes the first run")
	runs, err := fdb.GetWorkflowRunsByChat(ctx, forkdb.GetWorkflowRunsByChatParams{ChatID: parent.ID, RowLimit: 10})
	require.NoError(t, err)
	require.Len(t, runs, 1)
}

// TestForkCLIRerunSharedStep loses the server in the middle of a step that
// spawns two children and waits for the first. The first spawn finished,
// the second created its child and never finished, and the wait never ran.
// The rerun of the step replays the first spawn, reruns the second and
// runs the wait, so each spawn has its own child once, in the step's order.
func TestForkCLIRerunSharedStep(t *testing.T) {
	t.Parallel()
	f := newNestedSubagentsFixture(t, codersdk.Experiments{codersdk.ExperimentForkNestedSubagents}, Limits{})
	ctx := chatdTestContext(t)
	tools, err := f.server.subagentTools(ctx, func() database.Chat { return f.root }, f.root.LastModelConfigID)
	require.NoError(t, err)
	tools, err = f.server.appendForkTools(ctx, tools, f.root, f.root.LastModelConfigID)
	require.NoError(t, err)
	jf := newForkCLIRerunJournal(ctx, t, f.db, f.root)
	hooks, _ := newForkCLIHookTrigger(t, nil)
	d := newForkCLITestDispatcher(t, hooks, tools...)
	d.Env.Chat = f.root
	d.Scope.ActorID, d.Scope.OrganizationID, d.Scope.ChatID = f.root.OwnerID, f.root.OrganizationID, f.root.ID

	// Each worker has its own clock, so the renewer of the lost worker
	// never ticks and the new worker finds its lease expired.
	lost := quartz.NewMock(t)
	lost.Set(time.Now()).MustWait(ctx)
	next := quartz.NewMock(t)
	next.Set(time.Now().Add(forkCLIJournalLease + time.Second)).MustWait(ctx)
	lostOwner, nextOwner := uuid.New(), uuid.New()

	const spawn = `coder tool spawn_agent --json '{"type":"general","prompt":"do the work"}'`
	call := func(ctx context.Context, d *forkCLIDispatcher, clock *quartz.Mock, owner uuid.UUID, id, command string) forkCLIOutcome {
		t.Helper()
		toolCallID := chattool.ToolCallID(f.root.ID, jf.msg.ID, id)
		d.ToolCallContext = func(ctx context.Context, _ fantasy.ToolCallContent) context.Context {
			return workspacesdk.WithToolCallID(ctx, toolCallID)
		}
		scope := jf.scope(t)
		scope.Key.ProviderCallID, scope.Owner, scope.Clock = id, owner, clock
		return d.control(ctx, forkCLIControlCall{
			Shell:      forkCLIShellDetached,
			Call:       fantasy.ToolCallContent{ToolCallID: id, ToolName: forkCLIBashToolName, Input: forkCLIShellJSON(t, command)},
			Journal:    scope,
			ReplaySafe: f.server.forkCLIReplaySafe(f.root),
		})
	}
	childOf := func(out forkCLIOutcome) string {
		t.Helper()
		require.NoError(t, out.Err)
		require.Equal(t, forkclitool.CallCompleted, out.Result.Status, out.Result.Error)
		for _, part := range out.Result.Content {
			raw := part.JSON
			if len(raw) == 0 {
				raw = json.RawMessage(part.Text)
			}
			var res struct {
				ChatID string `json:"chat_id"`
			}
			if json.Unmarshal(raw, &res) == nil && res.ChatID != "" {
				return res.ChatID
			}
		}
		require.FailNow(t, "the result names no child", "%+v", out.Result.Content)
		return ""
	}

	// The lost worker runs the first spawn to its end.
	first := call(ctx, d, lost, lostOwner, "call_spawn_a", spawn)
	require.True(t, first.claimed)
	childA := childOf(first)

	// Its second spawn creates its child and then hangs until the server
	// is lost.
	hung := *d
	spawned := make(chan string, 1)
	hung.Env.Tools = make([]fantasy.AgentTool, len(tools))
	for i, tool := range tools {
		if tool.Info().Name != spawnAgentToolName {
			hung.Env.Tools[i] = tool
			continue
		}
		hung.Env.Tools[i] = forkCLIStubTool{AgentTool: tool, run: func(ctx context.Context, c fantasy.ToolCall) (fantasy.ToolResponse, error) {
			resp, err := tool.Run(ctx, c)
			if err != nil {
				return resp, err
			}
			id, _ := requireToolResponseMap(t, resp, false)["chat_id"].(string)
			spawned <- id
			<-ctx.Done()
			return fantasy.ToolResponse{}, ctx.Err()
		}}
	}
	lostCtx, lose := context.WithCancel(ctx)
	defer lose()
	done := make(chan forkCLIOutcome, 1)
	go func() {
		done <- call(lostCtx, &hung, lost, lostOwner, "call_spawn_b", spawn)
	}()
	childB := testutil.TryReceive(ctx, t, spawned)
	require.NotEmpty(t, childB)
	require.NotEqual(t, childA, childB)

	// The new worker reruns the step on the real tools.
	replayed := call(ctx, d, next, nextOwner, "call_spawn_a", spawn)
	require.False(t, replayed.claimed, "the finished spawn replays")
	require.Equal(t, childA, childOf(replayed))
	rerun := call(ctx, d, next, nextOwner, "call_spawn_b", spawn)
	require.True(t, rerun.claimed, "the lost spawn runs again")
	require.Equal(t, childB, childOf(rerun), "the rerun returns the child the lost run created")
	_, err = f.db.UpdateChatStatus(ctx, database.UpdateChatStatusParams{ID: uuid.MustParse(childA), Status: database.ChatStatusWaiting})
	require.NoError(t, err)
	wait := call(ctx, d, next, nextOwner, "call_wait", forkCLIWaitCommand(uuid.MustParse(childA)))
	require.NoError(t, wait.Err)
	require.True(t, wait.claimed)
	require.Equal(t, forkclitool.CallCompleted, wait.Result.Status, wait.Result.Error)

	// The lost worker ends late and changes nothing.
	lose()
	late := testutil.TryReceive(ctx, t, done)
	require.True(t, late.claimed)
	for id, child := range map[string]string{"call_spawn_a": childA, "call_spawn_b": childB} {
		row, ok := jf.row(ctx, t, forkCLIControlRequestID(f.root.ID, jf.msg.ID, id))
		require.True(t, ok, id)
		require.True(t, row.ReplaySafe, id)
		require.Equal(t, string(forkclitool.EventCompleted), row.State, id)
		require.Equal(t, []forkclitool.Association{{Kind: forkCLIAssociationChat, ID: child}}, forkCLIRowAssociations(t, row), id)
	}
	row, ok := jf.row(ctx, t, forkCLIControlRequestID(f.root.ID, jf.msg.ID, "call_wait"))
	require.True(t, ok)
	require.Equal(t, string(forkclitool.EventCompleted), row.State)

	children, err := f.db.GetChildChatsByParentIDs(ctx, database.GetChildChatsByParentIDsParams{ParentIds: []uuid.UUID{f.root.ID}})
	require.NoError(t, err)
	require.Len(t, children, 2, "each spawn has one child")
	sort.Slice(children, func(i, j int) bool { return children[i].Chat.CreatedAt.Before(children[j].Chat.CreatedAt) })
	require.Equal(t, []string{childA, childB}, []string{children[0].Chat.ID.String(), children[1].Chat.ID.String()}, "the children follow the step's order")
}
