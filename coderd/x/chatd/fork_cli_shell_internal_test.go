package chatd

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// forkCLIShellStore counts the build reads of forkCLIShell and fails them
// with err when it is set.
type forkCLIShellStore struct {
	database.Store
	builds *atomic.Int32
	err    error
}

func (s forkCLIShellStore) GetLatestWorkspaceBuildWithStatusByWorkspaceID(ctx context.Context, workspaceID uuid.UUID) (database.GetLatestWorkspaceBuildWithStatusByWorkspaceIDRow, error) {
	s.builds.Add(1)
	if s.err != nil {
		return database.GetLatestWorkspaceBuildWithStatusByWorkspaceIDRow{}, s.err
	}
	return s.Store.GetLatestWorkspaceBuildWithStatusByWorkspaceID(ctx, workspaceID)
}

// forkCLISeedShell creates a workspace whose latest build has transition,
// with job and agent as the build's job and agent.
func forkCLISeedShell(
	t *testing.T,
	db database.Store,
	workspace database.WorkspaceTable,
	transition database.WorkspaceTransition,
	job database.ProvisionerJob,
	agent database.WorkspaceAgent,
) (database.WorkspaceTable, database.WorkspaceAgent) {
	t.Helper()
	user := dbgen.User(t, db, database.User{})
	org := dbgen.Organization(t, db, database.Organization{})
	tv := dbgen.TemplateVersion(t, db, database.TemplateVersion{OrganizationID: org.ID, CreatedBy: user.ID})
	tpl := dbgen.Template(t, db, database.Template{CreatedBy: user.ID, OrganizationID: org.ID, ActiveVersionID: tv.ID})
	workspace.TemplateID, workspace.OwnerID, workspace.OrganizationID = tpl.ID, user.ID, org.ID
	workspace = dbgen.Workspace(t, db, workspace)
	job.InitiatorID, job.OrganizationID = user.ID, org.ID
	job = dbgen.ProvisionerJob(t, db, nil, job)
	dbgen.WorkspaceBuild(t, db, database.WorkspaceBuild{
		TemplateVersionID: tv.ID,
		WorkspaceID:       workspace.ID,
		JobID:             job.ID,
		Transition:        transition,
	})
	resource := dbgen.WorkspaceResource(t, db, database.WorkspaceResource{Transition: transition, JobID: job.ID})
	agent.ResourceID, agent.Name = resource.ID, "main"
	agent = dbgen.WorkspaceAgent(t, db, agent)
	// The step loads the row the store holds, with its connection times.
	agent, err := db.GetWorkspaceAgentByID(testutil.Context(t, testutil.WaitShort), agent.ID)
	require.NoError(t, err)
	return workspace, agent
}

// TestForkCLIShell maps the chat's binding, the latest build of its
// workspace and the agent row the step loaded to the shell state, with no
// query for a chat without a workspace and one for a bound chat.
func TestForkCLIShell(t *testing.T) {
	t.Parallel()
	now := dbtime.Now()
	at := func(at time.Time) sql.NullTime { return sql.NullTime{Time: at, Valid: true} }
	done := database.ProvisionerJob{StartedAt: at(now.Add(-time.Minute)), CompletedAt: at(now)}
	connected := database.WorkspaceAgent{FirstConnectedAt: at(now.Add(-time.Minute)), LastConnectedAt: at(now)}
	cases := []struct {
		name       string
		detached   bool
		workspace  database.WorkspaceTable
		transition database.WorkspaceTransition
		job        database.ProvisionerJob
		agent      database.WorkspaceAgent
		// load is whether the step loaded the agent row for the workspace.
		load bool
		// otherAgent is whether the loaded row is of another workspace.
		otherAgent bool
		err        error
		want       forkCLIShellState
	}{
		{name: "Detached", detached: true, want: forkCLIShellDetached},
		{name: "Ready", transition: database.WorkspaceTransitionStart, job: done, agent: connected, load: true, want: forkCLIShellReady},
		{name: "AgentNotLoaded", transition: database.WorkspaceTransitionStart, job: done, agent: connected, want: forkCLIShellUnknown},
		{name: "AgentOfOtherWorkspace", transition: database.WorkspaceTransitionStart, job: done, agent: connected, load: true, otherAgent: true, want: forkCLIShellUnknown},
		{name: "AgentConnecting", transition: database.WorkspaceTransitionStart, job: done, load: true, want: forkCLIShellUnknown},
		{
			name: "AgentDisconnected", transition: database.WorkspaceTransitionStart, job: done, load: true, want: forkCLIShellUnknown,
			agent: database.WorkspaceAgent{FirstConnectedAt: connected.FirstConnectedAt, LastConnectedAt: connected.LastConnectedAt, DisconnectedAt: at(now)},
		},
		{
			name: "AgentInactive", transition: database.WorkspaceTransitionStart, job: done, load: true, want: forkCLIShellUnknown,
			agent: database.WorkspaceAgent{FirstConnectedAt: at(now.Add(-time.Hour)), LastConnectedAt: at(now.Add(-time.Hour))},
		},
		{name: "BuildPending", transition: database.WorkspaceTransitionStart, agent: connected, load: true, want: forkCLIShellUnknown},
		{name: "BuildRunning", transition: database.WorkspaceTransitionStart, job: database.ProvisionerJob{StartedAt: done.StartedAt}, agent: connected, load: true, want: forkCLIShellUnknown},
		{
			name: "BuildFailed", transition: database.WorkspaceTransitionStart, agent: connected, load: true, want: forkCLIShellUnknown,
			job: database.ProvisionerJob{StartedAt: done.StartedAt, CompletedAt: done.CompletedAt, Error: sql.NullString{String: "boom", Valid: true}},
		},
		{name: "Stopped", transition: database.WorkspaceTransitionStop, job: done, load: true, want: forkCLIShellStopped},
		{name: "Stopping", transition: database.WorkspaceTransitionStop, job: database.ProvisionerJob{StartedAt: done.StartedAt}, load: true, want: forkCLIShellUnknown},
		{name: "DeleteBuilt", transition: database.WorkspaceTransitionDelete, job: done, load: true, want: forkCLIShellDetached},
		{name: "Deleted", workspace: database.WorkspaceTable{Deleted: true}, transition: database.WorkspaceTransitionStart, job: done, agent: connected, load: true, want: forkCLIShellDetached},
		{name: "ReadFails", transition: database.WorkspaceTransitionStart, job: done, agent: connected, load: true, err: xerrors.New("boom"), want: forkCLIShellUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, _ := dbtestutil.NewDB(t)
			var builds atomic.Int32
			server := &Server{
				db:                             forkCLIShellStore{Store: db, builds: &builds, err: tc.err},
				logger:                         slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
				clock:                          quartz.NewReal(),
				agentInactiveDisconnectTimeout: 30 * time.Second,
			}
			chat := database.Chat{ID: uuid.New()}
			workspaceCtx := &turnWorkspaceContext{server: server, chatStateMu: &sync.Mutex{}, currentChat: &chat}
			if !tc.detached {
				workspace, agent := forkCLISeedShell(t, db, tc.workspace, tc.transition, tc.job, tc.agent)
				chat.WorkspaceID = uuid.NullUUID{UUID: workspace.ID, Valid: true}
				if tc.load {
					workspaceCtx.agent, workspaceCtx.agentLoaded = agent, true
					workspaceCtx.cachedWorkspaceID = chat.WorkspaceID
					if tc.otherAgent {
						workspaceCtx.cachedWorkspaceID = uuid.NullUUID{UUID: uuid.New(), Valid: true}
					}
				}
			}
			ctx := testutil.Context(t, testutil.WaitShort)
			require.Equal(t, tc.want, server.forkCLIShell(ctx, workspaceCtx))
			wantBuilds := int32(1)
			if tc.detached {
				wantBuilds = 0
			}
			require.Equal(t, wantBuilds, builds.Load())
		})
	}
}
