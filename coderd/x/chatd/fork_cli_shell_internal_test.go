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

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIShellStore counts the build reads of forkCLIShell and fails them
// with err when it is set: every read when failures is zero, else the
// first failures reads.
type forkCLIShellStore struct {
	database.Store
	builds   *atomic.Int32
	err      error
	failures int32
}

func (s forkCLIShellStore) GetLatestWorkspaceBuildWithStatusByWorkspaceID(ctx context.Context, workspaceID uuid.UUID) (database.GetLatestWorkspaceBuildWithStatusByWorkspaceIDRow, error) {
	n := s.builds.Add(1)
	if s.err != nil && (s.failures == 0 || n <= s.failures) {
		return database.GetLatestWorkspaceBuildWithStatusByWorkspaceIDRow{}, s.err
	}
	return s.Store.GetLatestWorkspaceBuildWithStatusByWorkspaceID(ctx, workspaceID)
}

func (s forkCLIShellStore) ForkUnwrap() database.Store { return s.Store }

func (forkCLIShellStore) ForkWrap(inner forkdb.Store) forkdb.Store { return inner }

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

// TestForkCLIShell maps the chat's binding and the latest build of its
// workspace to the shell state, with no query for a chat without a
// workspace and one for a bound chat. The agent row never matters, and a
// failed read is an error.
func TestForkCLIShell(t *testing.T) {
	t.Parallel()
	now := dbtime.Now()
	at := func(at time.Time) sql.NullTime { return sql.NullTime{Time: at, Valid: true} }
	started := at(now.Add(-time.Minute))
	done := database.ProvisionerJob{StartedAt: started, CompletedAt: at(now)}
	failed := database.ProvisionerJob{StartedAt: started, CompletedAt: at(now), Error: sql.NullString{String: "boom", Valid: true}}
	canceled := database.ProvisionerJob{StartedAt: started, CompletedAt: at(now), CanceledAt: at(now)}
	disconnected := database.WorkspaceAgent{FirstConnectedAt: started, LastConnectedAt: started, DisconnectedAt: at(now)}
	cases := []struct {
		name       string
		detached   bool
		workspace  database.WorkspaceTable
		transition database.WorkspaceTransition
		job        database.ProvisionerJob
		agent      database.WorkspaceAgent
		// bound is whether the chat is bound to the build's agent.
		bound   bool
		readErr error
		want    forkCLIShellState
	}{
		{name: "Detached", detached: true, want: forkCLIShellDetached},
		{name: "Ready", transition: database.WorkspaceTransitionStart, job: done, want: forkCLIShellReady},
		{name: "ReadyAgentDisconnected", transition: database.WorkspaceTransitionStart, job: done, agent: disconnected, bound: true, want: forkCLIShellReady},
		{name: "BuildPending", transition: database.WorkspaceTransitionStart, bound: true, want: forkCLIShellBuilding},
		{name: "BuildRunning", transition: database.WorkspaceTransitionStart, job: database.ProvisionerJob{StartedAt: started}, bound: true, want: forkCLIShellBuilding},
		{name: "BuildCanceling", transition: database.WorkspaceTransitionStart, job: database.ProvisionerJob{StartedAt: started, CanceledAt: at(now)}, bound: true, want: forkCLIShellBuilding},
		{name: "BuildFailedBound", transition: database.WorkspaceTransitionStart, job: failed, bound: true, want: forkCLIShellReady},
		{name: "BuildFailedUnbound", transition: database.WorkspaceTransitionStart, job: failed, want: forkCLIShellBuildFailed},
		{name: "BuildCanceledBound", transition: database.WorkspaceTransitionStart, job: canceled, bound: true, want: forkCLIShellReady},
		{name: "BuildCanceledUnbound", transition: database.WorkspaceTransitionStart, job: canceled, want: forkCLIShellBuildFailed},
		{name: "Stopped", transition: database.WorkspaceTransitionStop, job: done, bound: true, want: forkCLIShellStopped},
		{name: "Stopping", transition: database.WorkspaceTransitionStop, job: database.ProvisionerJob{StartedAt: started}, bound: true, want: forkCLIShellBuilding},
		{name: "DeleteBuilt", transition: database.WorkspaceTransitionDelete, job: done, want: forkCLIShellDetached},
		{name: "Deleted", workspace: database.WorkspaceTable{Deleted: true}, transition: database.WorkspaceTransitionStart, job: done, bound: true, want: forkCLIShellDetached},
		{name: "ReadFails", transition: database.WorkspaceTransitionStart, job: done, bound: true, readErr: xerrors.New("boom")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, _ := dbtestutil.NewDB(t)
			var builds atomic.Int32
			server := &Server{db: forkCLIShellStore{Store: db, builds: &builds, err: tc.readErr}}
			chat := database.Chat{ID: uuid.New()}
			workspaceCtx := &turnWorkspaceContext{server: server, chatStateMu: &sync.Mutex{}, currentChat: &chat}
			if !tc.detached {
				workspace, agent := forkCLISeedShell(t, db, tc.workspace, tc.transition, tc.job, tc.agent)
				chat.WorkspaceID = uuid.NullUUID{UUID: workspace.ID, Valid: true}
				if tc.bound {
					chat.AgentID = uuid.NullUUID{UUID: agent.ID, Valid: true}
				}
			}
			ctx := testutil.Context(t, testutil.WaitShort)
			shell, err := server.forkCLIShell(ctx, workspaceCtx)
			if tc.readErr != nil {
				require.ErrorIs(t, err, tc.readErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, shell)
			wantBuilds := int32(1)
			if tc.detached {
				wantBuilds = 0
			}
			require.Equal(t, wantBuilds, builds.Load())
		})
	}
}
