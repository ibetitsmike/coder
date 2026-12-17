package coderd

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/testutil"
)

// forkChatStagedFileTarget returns the connected chat agent only when the
// chat owner may SSH into a running workspace. Lost access is final, and a
// workspace that is not ready is not.
func TestForkChatStagedFileTarget(t *testing.T) {
	t.Parallel()

	type fixture struct {
		db    database.Store
		org   database.Organization
		owner database.User
	}
	user := func(t *testing.T, f fixture, seed database.User) database.User {
		u := dbgen.User(t, f.db, seed)
		dbgen.OrganizationMember(t, f.db, database.OrganizationMember{UserID: u.ID, OrganizationID: f.org.ID})
		return u
	}
	connect := func(t *testing.T, db database.Store, agent database.WorkspaceAgent, last time.Time) {
		//nolint:gocritic // Test fixture.
		err := db.UpdateWorkspaceAgentConnectionByID(dbauthz.AsSystemRestricted(testutil.Context(t, testutil.WaitShort)), database.UpdateWorkspaceAgentConnectionByIDParams{
			ID:               agent.ID,
			FirstConnectedAt: sql.NullTime{Time: last, Valid: true},
			LastConnectedAt:  sql.NullTime{Time: last, Valid: true},
			UpdatedAt:        last,
		})
		require.NoError(t, err)
	}
	acl := func(u database.User, actions ...policy.Action) database.WorkspaceACL {
		return database.WorkspaceACL{u.ID.String(): {Permissions: actions}}
	}

	for _, tc := range []struct {
		name string
		// setup returns the chat to resolve and the agent that must come back,
		// or uuid.Nil when the call must fail.
		setup  func(t *testing.T, f fixture) (database.Chat, uuid.UUID)
		denied bool
		errMsg string
	}{
		{
			name: "Success",
			setup: func(t *testing.T, f fixture) (database.Chat, uuid.UUID) {
				ws := dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{OrganizationID: f.org.ID, OwnerID: f.owner.ID}).WithAgent().Do()
				connect(t, f.db, ws.Agents[0], dbtime.Now())
				return database.Chat{OwnerID: f.owner.ID, WorkspaceID: uuid.NullUUID{UUID: ws.Workspace.ID, Valid: true}}, ws.Agents[0].ID
			},
		},
		{
			name: "SharedWithSSH",
			setup: func(t *testing.T, f fixture) (database.Chat, uuid.UUID) {
				other := user(t, f, database.User{})
				ws := dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{
					OrganizationID: f.org.ID, OwnerID: other.ID,
					UserACL: acl(f.owner, policy.ActionRead, policy.ActionSSH),
				}).WithAgent().Do()
				connect(t, f.db, ws.Agents[0], dbtime.Now())
				return database.Chat{OwnerID: f.owner.ID, WorkspaceID: uuid.NullUUID{UUID: ws.Workspace.ID, Valid: true}}, ws.Agents[0].ID
			},
		},
		{
			name: "SharedWithoutSSH",
			setup: func(t *testing.T, f fixture) (database.Chat, uuid.UUID) {
				other := user(t, f, database.User{})
				ws := dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{
					OrganizationID: f.org.ID, OwnerID: other.ID,
					UserACL: acl(f.owner, policy.ActionRead, policy.ActionApplicationConnect),
				}).WithAgent().Do()
				connect(t, f.db, ws.Agents[0], dbtime.Now())
				return database.Chat{OwnerID: f.owner.ID, WorkspaceID: uuid.NullUUID{UUID: ws.Workspace.ID, Valid: true}}, uuid.Nil
			},
			denied: true,
		},
		{
			name: "NotShared",
			setup: func(t *testing.T, f fixture) (database.Chat, uuid.UUID) {
				other := user(t, f, database.User{})
				ws := dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{OrganizationID: f.org.ID, OwnerID: other.ID}).WithAgent().Do()
				connect(t, f.db, ws.Agents[0], dbtime.Now())
				return database.Chat{OwnerID: f.owner.ID, WorkspaceID: uuid.NullUUID{UUID: ws.Workspace.ID, Valid: true}}, uuid.Nil
			},
			denied: true,
		},
		{
			name: "SuspendedOwner",
			setup: func(t *testing.T, f fixture) (database.Chat, uuid.UUID) {
				suspended := user(t, f, database.User{Status: database.UserStatusSuspended})
				ws := dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{OrganizationID: f.org.ID, OwnerID: suspended.ID}).WithAgent().Do()
				connect(t, f.db, ws.Agents[0], dbtime.Now())
				return database.Chat{OwnerID: suspended.ID, WorkspaceID: uuid.NullUUID{UUID: ws.Workspace.ID, Valid: true}}, uuid.Nil
			},
			denied: true,
		},
		{
			// A deleted site owner keeps its roles, which would pass the
			// read and SSH checks on the workspace of another user.
			name: "DeletedActiveOwner",
			setup: func(t *testing.T, f fixture) (database.Chat, uuid.UUID) {
				other := user(t, f, database.User{})
				ws := dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{OrganizationID: f.org.ID, OwnerID: other.ID}).WithAgent().Do()
				connect(t, f.db, ws.Agents[0], dbtime.Now())
				deleted := user(t, f, database.User{RBACRoles: []string{rbac.RoleOwner().String()}})
				//nolint:gocritic // Test fixture.
				ctx := dbauthz.AsSystemRestricted(testutil.Context(t, testutil.WaitShort))
				require.NoError(t, f.db.UpdateUserDeletedByID(ctx, deleted.ID))
				row, err := f.db.GetUserByID(ctx, deleted.ID)
				require.NoError(t, err)
				require.True(t, row.Deleted)
				require.Equal(t, database.UserStatusActive, row.Status)
				return database.Chat{OwnerID: deleted.ID, WorkspaceID: uuid.NullUUID{UUID: ws.Workspace.ID, Valid: true}}, uuid.Nil
			},
			denied: true,
			errMsg: "chat owner was deleted",
		},
		{
			name: "WorkspaceDeleted",
			setup: func(t *testing.T, f fixture) (database.Chat, uuid.UUID) {
				ws := dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{OrganizationID: f.org.ID, OwnerID: f.owner.ID}).WithAgent().Do()
				connect(t, f.db, ws.Agents[0], dbtime.Now())
				//nolint:gocritic // Test fixture.
				err := f.db.UpdateWorkspaceDeletedByID(dbauthz.AsSystemRestricted(testutil.Context(t, testutil.WaitShort)), database.UpdateWorkspaceDeletedByIDParams{ID: ws.Workspace.ID, Deleted: true})
				require.NoError(t, err)
				return database.Chat{OwnerID: f.owner.ID, WorkspaceID: uuid.NullUUID{UUID: ws.Workspace.ID, Valid: true}}, uuid.Nil
			},
			denied: true,
		},
		{
			name: "WorkspaceStopped",
			setup: func(t *testing.T, f fixture) (database.Chat, uuid.UUID) {
				ws := dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{OrganizationID: f.org.ID, OwnerID: f.owner.ID}).
					Seed(database.WorkspaceBuild{Transition: database.WorkspaceTransitionStop}).WithAgent().Do()
				return database.Chat{OwnerID: f.owner.ID, WorkspaceID: uuid.NullUUID{UUID: ws.Workspace.ID, Valid: true}}, uuid.Nil
			},
			errMsg: "workspace is stopped",
		},
		{
			name: "WorkspaceStarting",
			setup: func(t *testing.T, f fixture) (database.Chat, uuid.UUID) {
				ws := dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{OrganizationID: f.org.ID, OwnerID: f.owner.ID}).
					Starting().WithAgent().Do()
				return database.Chat{OwnerID: f.owner.ID, WorkspaceID: uuid.NullUUID{UUID: ws.Workspace.ID, Valid: true}}, uuid.Nil
			},
			errMsg: "workspace is starting",
		},
		{
			name: "NoAgents",
			setup: func(t *testing.T, f fixture) (database.Chat, uuid.UUID) {
				ws := dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{OrganizationID: f.org.ID, OwnerID: f.owner.ID}).Do()
				return database.Chat{OwnerID: f.owner.ID, WorkspaceID: uuid.NullUUID{UUID: ws.Workspace.ID, Valid: true}}, uuid.Nil
			},
			errMsg: "workspace has no agents",
		},
		{
			name: "AgentNeverConnected",
			setup: func(t *testing.T, f fixture) (database.Chat, uuid.UUID) {
				ws := dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{OrganizationID: f.org.ID, OwnerID: f.owner.ID}).WithAgent().Do()
				return database.Chat{OwnerID: f.owner.ID, WorkspaceID: uuid.NullUUID{UUID: ws.Workspace.ID, Valid: true}}, uuid.Nil
			},
			errMsg: "agent is ",
		},
		{
			name: "AgentDisconnected",
			setup: func(t *testing.T, f fixture) (database.Chat, uuid.UUID) {
				ws := dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{OrganizationID: f.org.ID, OwnerID: f.owner.ID}).WithAgent().Do()
				connect(t, f.db, ws.Agents[0], dbtime.Now().Add(-time.Hour))
				return database.Chat{OwnerID: f.owner.ID, WorkspaceID: uuid.NullUUID{UUID: ws.Workspace.ID, Valid: true}}, uuid.Nil
			},
			errMsg: "agent is disconnected",
		},
		{
			name: "Unbound",
			setup: func(_ *testing.T, f fixture) (database.Chat, uuid.UUID) {
				return database.Chat{OwnerID: f.owner.ID}, uuid.Nil
			},
			errMsg: "the chat has no workspace",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, _ := dbtestutil.NewDB(t)
			f := fixture{db: db, org: dbgen.Organization(t, db, database.Organization{})}
			f.owner = user(t, f, database.User{})
			chat, want := tc.setup(t, f)

			api := &API{Options: &Options{
				Database:                       dbauthzTestStore(t, db),
				Authorizer:                     rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry()),
				AgentInactiveDisconnectTimeout: time.Minute,
			}}
			ctx := dbauthz.AsChatd(testutil.Context(t, testutil.WaitMedium))
			got, err := api.forkChatStagedFileTarget(ctx, chat)
			if want != uuid.Nil {
				require.NoError(t, err)
				require.Equal(t, want, got)
				return
			}
			require.Error(t, err)
			require.Equal(t, uuid.Nil, got)
			require.Equal(t, tc.denied, errors.Is(err, chatd.ErrStagedFileAccessDenied), "denied: %v", err)
			if tc.errMsg != "" {
				require.ErrorContains(t, err, tc.errMsg)
			}
		})
	}
}
