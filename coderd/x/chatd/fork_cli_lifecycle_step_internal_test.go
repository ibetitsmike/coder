package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/toolsdk/workspacetools"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// forkCLILifecycle builds the workspaces of the lifecycle tools from bash.
// Each build it makes is done, and its agent is ready and connected, so the
// next step's shell state is ready after a create or a start.
type forkCLILifecycle struct {
	*fakeWorkspaces
	template uuid.UUID
	starts   atomic.Int32
}

func newForkCLILifecycle(t *testing.T) *forkCLILifecycle {
	return &forkCLILifecycle{fakeWorkspaces: &fakeWorkspaces{t: t, conns: &sync.Map{}, conn: &forkCLIParityConn{}}, template: uuid.New()}
}

// setup seeds the template and gives the server the lifecycle functions.
func (w *forkCLILifecycle) setup(server *Server, db database.Store, user database.User, org database.Organization) {
	w.db = db
	version := dbgen.TemplateVersion(w.t, db, database.TemplateVersion{OrganizationID: org.ID, CreatedBy: user.ID})
	dbgen.Template(w.t, db, database.Template{
		ID:              w.template,
		OrganizationID:  org.ID,
		CreatedBy:       user.ID,
		ActiveVersionID: version.ID,
		AgentsAllowed:   true,
	})
	server.createWorkspaceFn = w.create
	server.buildWorkspaceFn = w.build
	server.agentConnFn = func(_ context.Context, agentID uuid.UUID) (workspacesdk.AgentConn, func(), error) {
		conn, ok := w.conns.Load(agentID)
		if !ok {
			return nil, nil, xerrors.Errorf("no connection for agent %s", agentID)
		}
		return conn.(workspacesdk.AgentConn), func() {}, nil
	}
	server.agentInactiveDisconnectTimeout = time.Hour
}

func (w *forkCLILifecycle) create(ctx context.Context, ownerID, chatID uuid.UUID, req codersdk.CreateWorkspaceRequest) (codersdk.Workspace, database.Chat, error) {
	workspace, chat, err := w.fakeWorkspaces.create(ctx, ownerID, chatID, req)
	if err != nil {
		return workspace, chat, err
	}
	return workspace, chat, w.connect(ctx, workspace.ID)
}

// build stops the workspace, or starts it with a new agent.
func (w *forkCLILifecycle) build(ctx context.Context, ownerID, workspaceID uuid.UUID, req codersdk.CreateWorkspaceBuildRequest) (codersdk.WorkspaceBuild, error) {
	if req.Transition == codersdk.WorkspaceTransitionStop {
		return w.stop(ctx, ownerID, workspaceID, req)
	}
	if req.Transition != codersdk.WorkspaceTransitionStart {
		return codersdk.WorkspaceBuild{}, xerrors.Errorf("unexpected transition %q", req.Transition)
	}
	w.starts.Add(1)
	workspace, err := w.db.GetWorkspaceByID(ctx, workspaceID)
	if err != nil {
		return codersdk.WorkspaceBuild{}, err
	}
	latest, err := w.db.GetLatestWorkspaceBuildByWorkspaceID(ctx, workspaceID)
	if err != nil {
		return codersdk.WorkspaceBuild{}, err
	}
	built := dbfake.WorkspaceBuild(w.t, w.db, workspace.WorkspaceTable()).
		Seed(database.WorkspaceBuild{BuildNumber: latest.BuildNumber + 1, Transition: database.WorkspaceTransitionStart}).
		WithAgent().
		Do()
	w.mu.Lock()
	if w.agents == nil {
		w.agents = map[uuid.UUID][]uuid.UUID{}
	}
	for _, agent := range built.Agents {
		w.conns.Store(agent.ID, w.conn)
		w.agents[workspaceID] = append(w.agents[workspaceID], agent.ID)
	}
	w.mu.Unlock()
	for _, agent := range built.Agents {
		if err := w.db.UpdateWorkspaceAgentLifecycleStateByID(ctx, database.UpdateWorkspaceAgentLifecycleStateByIDParams{
			ID:             agent.ID,
			LifecycleState: database.WorkspaceAgentLifecycleStateReady,
		}); err != nil {
			return codersdk.WorkspaceBuild{}, err
		}
	}
	return codersdk.WorkspaceBuild{ID: built.Build.ID}, w.connect(ctx, workspaceID)
}

// connect marks the agents of the workspace's latest build connected.
func (w *forkCLILifecycle) connect(ctx context.Context, workspaceID uuid.UUID) error {
	agents, err := w.db.GetWorkspaceAgentsInLatestBuildByWorkspaceID(ctx, workspaceID)
	if err != nil {
		return err
	}
	now := dbtime.Now()
	for _, agent := range agents {
		if err := w.db.UpdateWorkspaceAgentConnectionByID(ctx, database.UpdateWorkspaceAgentConnectionByIDParams{
			ID: agent.ID, FirstConnectedAt: sql.NullTime{Time: now, Valid: true}, LastConnectedAt: sql.NullTime{Time: now, Valid: true}, UpdatedAt: now,
		}); err != nil {
			return err
		}
	}
	return nil
}

// counts is the number of creates, stops and starts.
func (w *forkCLILifecycle) counts() (creates, stops, starts int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.creates), len(w.stops), int(w.starts.Load())
}

func (w *forkCLILifecycle) createCommand() string {
	return `coder tool create_workspace --json '{"template_id":"` + w.template.String() + `"}'`
}

// TestForkCLILifecycleStep runs create, stop and start through bash in a
// chat that has no shell when each call starts, or whose shell the call
// replaces. The step after a create or a start sees the shell ready, the
// step after a stop sees the workspace stopped, and a second create
// returns the bound workspace and creates nothing.
func TestForkCLILifecycleStep(t *testing.T) {
	t.Parallel()
	w := newForkCLILifecycle(t)
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		setup:   w.setup,
		steps: [][]chattest.AnthropicChunk{
			forkCLIBashStep(t, w.createCommand()),
			forkCLIBashStep(t, "ls"),
			forkCLIBashStep(t, "coder tool stop_workspace"),
			forkCLIBashStep(t, "ls"),
			forkCLIBashStep(t, "coder tool start_workspace"),
			forkCLIBashStep(t, "ls"),
			forkCLIBashStep(t, w.createCommand()),
		},
	})
	chat := f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), 8)
	creates, stops, starts := w.counts()
	require.Equal(t, 1, creates)
	require.Equal(t, 1, stops)
	require.Equal(t, 1, starts)
	w.mu.Lock()
	require.Len(t, w.created, 1)
	workspaceID := w.created[0].ID
	w.mu.Unlock()
	require.Equal(t, uuid.NullUUID{UUID: workspaceID, Valid: true}, chat.WorkspaceID)

	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 7)
	for _, i := range []int{1, 5} {
		require.Contains(t, string(results[i].Result), "bash is not available in this chat yet", i)
	}
	require.Contains(t, string(results[3].Result), "the workspace is stopped")
	require.Contains(t, string(results[6].Result), "already_exists")

	var tools []string
	for _, row := range f.controlRows(t) {
		require.Equal(t, string(forkclitool.EventCompleted), row.State, row.ToolID)
		require.True(t, row.ReplaySafe, row.ToolID)
		tools = append(tools, row.ToolID)
	}
	require.ElementsMatch(t, []string{
		"builtin:create_workspace", "builtin:stop_workspace", "builtin:start_workspace", "builtin:create_workspace",
	}, tools)
}

// forkCLILifecycleBlock is a create that waits until its context ends. It
// reports the context's error and creates nothing.
func forkCLILifecycleBlock(started chan<- struct{}, canceled chan<- error) chattool.CreateWorkspaceFn {
	var once atomic.Bool
	return func(ctx context.Context, _, _ uuid.UUID, _ codersdk.CreateWorkspaceRequest) (codersdk.Workspace, database.Chat, error) {
		if once.CompareAndSwap(false, true) {
			started <- struct{}{}
		}
		<-ctx.Done()
		canceled <- ctx.Err()
		return codersdk.Workspace{}, database.Chat{}, ctx.Err()
	}
}

// TestForkCLILifecycleStepLostLease takes the running create's lease, as a
// worker that found it expired would. The create's context ends before it
// returns, so a create whose transaction is open rolls back. The call ends
// uncertain, the chat stays unbound, and the model reads that the same
// command is safe to run again.
func TestForkCLILifecycleStepLostLease(t *testing.T) {
	t.Parallel()
	started := make(chan struct{}, 1)
	canceled := make(chan error, 1)
	w := newForkCLILifecycle(t)
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		setup: func(server *Server, db database.Store, user database.User, org database.Organization) {
			w.setup(server, db, user, org)
			server.createWorkspaceFn = forkCLILifecycleBlock(started, canceled)
		},
		steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, w.createCommand())},
	})
	testutil.RequireReceive(f.ctx, t, started)
	rows := f.controlRows(t)
	require.Len(t, rows, 1)
	row := rows[0]
	require.Equal(t, "builtin:create_workspace", row.ToolID)
	require.True(t, row.ReplaySafe)
	_, err := f.store.fdb.UpdateChatNestedCall(f.ctx, forkdb.UpdateChatNestedCallParams{
		State:          row.State,
		Associations:   row.Associations,
		Result:         row.Result,
		ResultDigest:   row.ResultDigest,
		NewFence:       row.Fence + 1,
		LeaseOwner:     uuid.NullUUID{UUID: uuid.New(), Valid: true},
		LeaseExpiresAt: row.LeaseExpiresAt,
		LastSeq:        row.LastSeq,
		Deliveries:     row.Deliveries,
		FinishedAt:     row.FinishedAt,
		Now:            dbtime.Now(),
		RequestID:      row.RequestID,
		ChatID:         row.ChatID,
		Fence:          row.Fence,
	})
	require.NoError(t, err)
	require.ErrorIs(t, testutil.RequireReceive(f.ctx, t, canceled), context.Canceled)

	chat := f.wait(t, database.ChatStatusWaiting)
	require.False(t, chat.WorkspaceID.Valid)
	require.Len(t, f.streams(), 2)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	require.Contains(t, string(results[0].Result), "the outcome of the call could not be recorded")
	require.Contains(t, string(results[0].Result), "It is safe to run the same command again")
}

// TestForkCLILifecycleStepInterrupt interrupts the chat while the create
// runs: the create's context ends, the interrupt answers the bash call,
// and nothing creates a workspace after it.
func TestForkCLILifecycleStepInterrupt(t *testing.T) {
	t.Parallel()
	started := make(chan struct{}, 1)
	canceled := make(chan error, 1)
	w := newForkCLILifecycle(t)
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		setup: func(server *Server, db database.Store, user database.User, org database.Organization) {
			w.setup(server, db, user, org)
			server.createWorkspaceFn = forkCLILifecycleBlock(started, canceled)
		},
		steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, w.createCommand())},
	})
	testutil.RequireReceive(f.ctx, t, started)
	chat, err := f.store.db.GetChatByID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	_, _, err = f.server.InterruptChat(f.ctx, chat)
	require.NoError(t, err)
	require.ErrorIs(t, testutil.RequireReceive(f.ctx, t, canceled), context.Canceled)

	chat = f.wait(t, database.ChatStatusWaiting)
	require.False(t, chat.WorkspaceID.Valid)
	require.Len(t, f.streams(), 1)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	require.Contains(t, string(results[0].Result), interruptedToolResultErrorMessage)
	select {
	case err := <-canceled:
		t.Fatalf("a second create ran: %v", err)
	default:
	}
}

// TestForkCLILifecycleStepRefresh creates a workspace from bash in a chat
// that has none, and checks that the next steps of the same turn see the
// new binding, not the snapshot of the first step. After the create,
// whoami names the new workspace and agent with a new catalog digest, list
// shows the new agent's MCP tool, and a script runs on the new agent. When
// a start build is still pending after the create, the next step's shell is
// building: whoami names the workspace, no agent's tools join the catalog
// and the script starts nowhere.
func TestForkCLILifecycleStepRefresh(t *testing.T) {
	t.Parallel()
	whoami := func(t *testing.T, result workspacetools.ExecuteResult) forkclitool.Whoami {
		t.Helper()
		require.Equal(t, forkclitool.ExitOK, result.ExitCode, result.Output)
		var got forkclitool.Whoami
		require.NoError(t, json.Unmarshal([]byte(result.Output), &got), result.Output)
		require.NotEmpty(t, got.Grant.PolicyDigest)
		return got
	}
	for _, pending := range []bool{false, true} {
		name := "Ready"
		if pending {
			name = "Building"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			parity := &forkCLIParityConn{}
			w := newForkCLILifecycle(t)
			w.conn = forkCLIScriptParityConn{parity}
			setup := func(server *Server, db database.Store, user database.User, org database.Organization) {
				w.setup(server, db, user, org)
				server.createWorkspaceFn = func(ctx context.Context, ownerID, chatID uuid.UUID, req codersdk.CreateWorkspaceRequest) (codersdk.Workspace, database.Chat, error) {
					workspace, chat, err := w.create(ctx, ownerID, chatID, req)
					if err != nil {
						return workspace, chat, err
					}
					agents, err := db.GetWorkspaceAgentsInLatestBuildByWorkspaceID(ctx, workspace.ID)
					if err != nil || len(agents) != 1 {
						return workspace, chat, xerrors.Errorf("the new workspace has %d agents: %v", len(agents), err)
					}
					seedWorkspaceMCP(t, db, agents[0], "workspace", "")
					if pending {
						latest, err := db.GetLatestWorkspaceBuildByWorkspaceID(ctx, workspace.ID)
						if err != nil {
							return workspace, chat, err
						}
						table, err := db.GetWorkspaceByID(ctx, workspace.ID)
						if err != nil {
							return workspace, chat, err
						}
						dbfake.WorkspaceBuild(t, db, table.WorkspaceTable()).
							Seed(database.WorkspaceBuild{BuildNumber: latest.BuildNumber + 1, Transition: database.WorkspaceTransitionStart}).
							Starting().
							Do()
					}
					return workspace, chat, nil
				}
			}
			steps := [][]chattest.AnthropicChunk{
				forkCLIBashStep(t, "coder tool whoami --output json"),
				forkCLIBashStep(t, w.createCommand()),
				forkCLIBashStep(t, "coder tool whoami --output json"),
				forkCLIBashStep(t, "coder tool list"),
				forkCLIBashStep(t, "echo hi"),
			}
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				control:      forkCLIControlScope(),
				script:       true,
				workspaceMCP: "workspace",
				setup:        setup,
				steps:        steps,
			})
			chat := f.wait(t, database.ChatStatusWaiting)
			w.mu.Lock()
			require.Len(t, w.created, 1)
			workspaceID := w.created[0].ID
			w.mu.Unlock()
			require.Equal(t, uuid.NullUUID{UUID: workspaceID, Valid: true}, chat.WorkspaceID)

			results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
			require.Len(t, results, len(steps))
			execute := make([]workspacetools.ExecuteResult, len(results))
			for i, part := range results[:4] {
				require.NoError(t, json.Unmarshal(part.Result, &execute[i]), string(part.Result))
			}
			before := whoami(t, execute[0])
			require.Equal(t, uuid.Nil, before.Grant.WorkspaceID)
			require.Equal(t, uuid.Nil, before.Grant.AgentID)
			require.Equal(t, forkclitool.ExitOK, execute[1].ExitCode, execute[1].Output)
			after := whoami(t, execute[2])
			require.Equal(t, workspaceID, after.Grant.WorkspaceID)
			require.Equal(t, forkclitool.ExitOK, execute[3].ExitCode, execute[3].Output)

			if pending {
				// The pending build has no agent yet, so no agent's tools
				// join the catalog and no script starts.
				require.NotContains(t, execute[3].Output, "workspace__echo")
				require.Contains(t, string(results[4].Result), "the workspace is building")
				require.Empty(t, parity.recorded())
				return
			}
			require.NotEqual(t, before.Grant.PolicyDigest, after.Grant.PolicyDigest)
			require.Contains(t, execute[3].Output, "workspace__echo")
			w.mu.Lock()
			agents := w.agents[workspaceID]
			w.mu.Unlock()
			require.Len(t, agents, 1)
			require.Equal(t, agents[0], after.Grant.AgentID)
			var script workspacetools.ExecuteResult
			require.NoError(t, json.Unmarshal(results[4].Result, &script), string(results[4].Result))
			// The parity agent reports no shell, so the script result
			// has the old agent note and no other.
			require.Equal(t, forkCLIScriptLegacyNote, script.Note)
			require.Equal(t, []string{"start echo hi"}, parity.recorded())
		})
	}
}

// TestForkCLIUncertainHint adds a hint only to an uncertain result of a
// lifecycle tool or of a built-in tool that repeats its effect, and leaves
// the result it was given unchanged.
func TestForkCLIUncertainHint(t *testing.T) {
	t.Parallel()
	const message = "the call was lost after it started work"
	uncertain := func(tool string) forkclitool.CallResult {
		return forkclitool.CallResult{
			ToolID: forkCLIControlPauseToolID(tool),
			Status: forkclitool.CallUncertain,
			Error:  forkclitool.NewError(forkclitool.ErrorUncertain, message),
		}
	}
	for _, tool := range []string{"create_workspace", "start_workspace", "stop_workspace"} {
		in := uncertain(tool)
		out := forkCLIUncertainHint(in)
		require.Equal(t, message, in.Error.Message)
		require.Contains(t, out.Error.Message, message+". The workspace may have changed.")
		require.Contains(t, out.Error.Message, "It is safe to run the same command again")
	}
	for _, tool := range []string{"process_signal", "manage_automations", "not_declared"} {
		in := uncertain(tool)
		out := forkCLIUncertainHint(in)
		require.Equal(t, message, in.Error.Message)
		require.Equal(t, message+". The command may have taken effect. Running it again repeats its effect, so check whether it took effect before you run it again", out.Error.Message, tool)
	}

	for _, tool := range []string{forkCLIListTemplates, "write_file", "attach_file", spawnAgentToolName} {
		other := uncertain(tool)
		require.Equal(t, other, forkCLIUncertainHint(other), tool)
	}
	mcp := uncertain("process_signal")
	mcp.ToolID = forkclitool.ToolID{Source: forkclitool.SourceMCPWorkspace, Scope: "srv", Name: "process_signal"}.String()
	require.Equal(t, mcp, forkCLIUncertainHint(mcp))
	failed := uncertain("create_workspace")
	failed.Status = forkclitool.CallError
	require.Equal(t, failed, forkCLIUncertainHint(failed))
	empty := uncertain("process_signal")
	empty.Error = nil
	require.Equal(t, empty, forkCLIUncertainHint(empty))
}
