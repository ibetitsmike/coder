package chatd

// This file tests the workspace creation limits of the fork-runaway-guard
// experiment. TestForkCreateWorkspaceLimit tests them on coderd's real
// workspace creation.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	promtest "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkWorkspaceCreationLimits(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T, limits creationLimits) (creationLimitFixture, func(database.Chat, error) error) {
		f := newCreationLimitFixture(t, creationLimits{perRootChat: 100, perUser: 100})
		setCreationLimits(t, f.fdb, f.root.OrganizationID, creationLimits{perRootChat: 100, perUser: 100}, limits)
		current, err := f.db.GetWorkspaceByID(chatdTestContext(t), f.root.WorkspaceID.UUID)
		require.NoError(t, err)
		// create creates a workspace of chat in a transaction that ends with
		// end.
		return f, func(chat database.Chat, end error) error {
			ctx := chatdTestContext(t)
			return f.db.InTx(func(tx database.Store) error {
				workspace := dbgen.Workspace(t, tx, database.WorkspaceTable{TemplateID: current.TemplateID, OwnerID: chat.OwnerID, OrganizationID: chat.OrganizationID})
				if err := f.server.ForkRecordWorkspaceCreation(ctx, tx, chat, workspace.ID); err != nil {
					return err
				}
				return end
			}, nil)
		}
	}
	requireRefused := func(t *testing.T, err error, scope, text string) {
		t.Helper()
		var limited *creationLimitError
		require.ErrorAs(t, err, &limited)
		require.Equal(t, scope, limited.scope)
		require.Contains(t, err.Error(), text)
		require.Contains(t, err.Error(), "Use a workspace that exists, or ask the user. Do not retry before then.")
	}

	t.Run("PerRootChat", func(t *testing.T) {
		t.Parallel()
		f, create := setup(t, creationLimits{perRootChat: 2, perUser: 100})
		child := f.mustSpawn(t, f.root)
		require.NoError(t, create(f.root, nil))
		failed := xerrors.New("the build could not start")
		require.ErrorIs(t, create(f.root, failed), failed, "a creation that rolls back does not count")
		require.NoError(t, create(child, nil))
		requireRefused(t, create(child, nil), creationScopeRootChat, "This chat and its subagents created 2 workspaces in the last hour")
		require.InDelta(t, 1, promtest.ToFloat64(f.server.creationGuard.limited.WithLabelValues("workspace", creationScopeRootChat)), 0)
		require.NoError(t, create(f.otherRoot(t, f.root.OwnerID), nil))

		f.exec(t, `UPDATE chatd.chat_workspace_creations SET created_at = NOW() - INTERVAL '61 minutes'`)
		require.NoError(t, create(f.root, nil))
		var records int
		count := func() int {
			require.NoError(t, f.sqlDB.QueryRowContext(chatdTestContext(t), `SELECT COUNT(*) FROM chatd.chat_workspace_creations`).Scan(&records))
			return records
		}
		require.Equal(t, 4, count())
		f.exec(t, `UPDATE chatd.chat_workspace_creations SET created_at = NOW() - INTERVAL '25 hours'`)
		require.NoError(t, create(f.root, nil))
		require.Equal(t, 1, count(), "records older than a day are deleted")
	})

	t.Run("PerUser", func(t *testing.T) {
		t.Parallel()
		f, create := setup(t, creationLimits{perRootChat: 100, perUser: 2})
		require.NoError(t, create(f.root, nil))
		require.NoError(t, create(f.otherRoot(t, f.root.OwnerID), nil))
		requireRefused(t, create(f.root, nil), "user", "The agents and automations of this user created 2 workspaces")
		require.NoError(t, create(f.otherRoot(t, dbgen.User(t, f.db, database.User{}).ID), nil))
		elsewhere := f.root
		elsewhere.OrganizationID = uuid.New()
		require.NoError(t, f.server.ForkRecordWorkspaceCreation(chatdTestContext(t), f.db, elsewhere, f.root.WorkspaceID.UUID))
	})

	t.Run("NamesTheLimitThatBlocksLonger", func(t *testing.T) {
		t.Parallel()
		f, create := setup(t, creationLimits{perRootChat: 1, perUser: 2})
		require.NoError(t, create(f.root, nil))
		f.exec(t, `UPDATE chatd.chat_workspace_creations SET created_at = NOW() - INTERVAL '50 minutes'`)
		require.NoError(t, create(f.otherRoot(t, f.root.OwnerID), nil))
		setCreationLimits(t, f.fdb, f.root.OrganizationID, creationLimits{}, creationLimits{perRootChat: 1, perUser: 1})
		err := create(f.root, nil)
		requireRefused(t, err, "user", "The next one is possible at ")
		limited, _ := errors.AsType[*creationLimitError](err)
		require.Greater(t, time.Until(limited.next), 50*time.Minute, "not when the limit per root chat has room")
	})

	t.Run("FailedRead", func(t *testing.T) {
		t.Parallel()
		f, _ := setup(t, creationLimits{perRootChat: 2, perUser: 2})
		store := &runawaySettingsStore{Store: f.db, err: xerrors.New("no settings")}
		require.ErrorIs(t, f.server.ForkRecordWorkspaceCreation(chatdTestContext(t), store, f.root, f.root.WorkspaceID.UUID), store.err)
		require.ErrorIs(t, f.server.creationGuard.checkChat(chatdTestContext(t), store, forkdb.GetChatCreationLimitHitParams{OrganizationID: f.root.OrganizationID, OwnerID: f.root.OwnerID}), store.err)
	})

	t.Run("Concurrent", func(t *testing.T) {
		t.Parallel()
		const creations = 4
		f, create := setup(t, creationLimits{perRootChat: 100, perUser: 2})
		ctx := chatdTestContext(t)
		require.NoError(t, create(f.root, nil))
		lockID := creationLockID(creationKindWorkspace, f.root.OrganizationID, f.root.OwnerID)
		errs := make(chan error, creations)
		require.NoError(t, f.db.InTx(func(tx database.Store) error {
			if err := tx.AcquireLock(ctx, lockID); err != nil {
				return err
			}
			for range creations {
				go func() { errs <- create(f.root, nil) }()
			}
			testutil.Eventually(ctx, t, func(ctx context.Context) bool {
				waiting, err := advisoryLockWaiters(ctx, f.sqlDB, lockID)
				return err == nil && waiting == creations
			}, testutil.IntervalFast, "the creations wait for the lock")
			// Another user does not wait for this one.
			return create(f.otherRoot(t, dbgen.User(t, f.db, database.User{}).ID), nil)
		}, nil))
		passed := 0
		for range creations {
			if err := testutil.TryReceive(ctx, t, errs); err == nil {
				passed++
			} else {
				requireRefused(t, err, "user", "created 2 workspaces")
			}
		}
		require.Equal(t, 1, passed)
	})

	t.Run("Off", func(t *testing.T) {
		t.Parallel()
		f := newNestedSubagentsFixture(t, nil, Limits{})
		// No store: a query would panic.
		require.NoError(t, f.server.ForkRecordWorkspaceCreation(chatdTestContext(t), nil, f.root, uuid.New()))
	})
}

// TestForkSpawnWorkspaceCreationLimit runs a spawn with its own workspace into
// the workspace limit. The spawn fails with the code of the limit.
func TestForkSpawnWorkspaceCreationLimit(t *testing.T) {
	t.Parallel()

	f := newIsolationFixture(t, codersdk.Experiments{
		codersdk.ExperimentForkSubagentIsolation, codersdk.ExperimentForkSpawnFailures, codersdk.ExperimentForkRunawayGuard,
	})
	workspaces := &fakeWorkspaces{t: t, db: f.db}
	root, _ := f.workspaceRoot(t, workspaces)
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	setCreationLimits(t, fdb, root.OrganizationID, creationLimits{}, creationLimits{perRootChat: 1, perUser: 100})
	f.server.createWorkspaceFn = func(ctx context.Context, ownerID, chatID uuid.UUID, req codersdk.CreateWorkspaceRequest) (codersdk.Workspace, database.Chat, error) {
		workspace, chat, err := workspaces.create(ctx, ownerID, chatID, req)
		if err == nil {
			err = f.server.ForkRecordWorkspaceCreation(ctx, f.db, chat, workspace.ID)
		}
		return workspace, chat, err
	}
	args := map[string]any{"isolation": "workspace"}
	resp := f.spawn(t, root, args)
	require.False(t, resp.IsError, resp.Content)
	resp = f.spawn(t, root, args)
	require.True(t, resp.IsError, resp.Content)
	spawnFailureWant{"creation_limit", false, "isolation", 1, "created 1 workspaces in the last hour"}.require(t, resp.Content)
}
