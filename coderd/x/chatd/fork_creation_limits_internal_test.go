package chatd

// This file tests the chat creation limits of the fork-runaway-guard
// experiment on the real spawn_agent tool and on automation runs.

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	promtest "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

const (
	setAge  = `UPDATE chats SET created_at = NOW() - $2::interval WHERE id = $1`
	archive = `UPDATE chats SET archived = true WHERE id = $1`
)

// creationLimitFixture is a server with the experiment on and small limits.
type creationLimitFixture struct{ nestedSubagentsFixture }

func newCreationLimitFixture(t *testing.T, chats creationLimits, experiments ...codersdk.Experiment) creationLimitFixture {
	t.Helper()
	experiments = append(experiments, codersdk.ExperimentForkRunawayGuard, codersdk.ExperimentForkSpawnFailures)
	f := creationLimitFixture{newNestedSubagentsFixture(t, experiments, Limits{})}
	setCreationLimits(t, f.fdb, f.root.OrganizationID, chats, creationLimits{})
	return f
}

// setCreationLimits stores the limits of an organization. A zero limit keeps
// the default. The limits apply with the detection off.
func setCreationLimits(t *testing.T, fdb forkdb.Store, organizationID uuid.UUID, chats, workspaces creationLimits) {
	t.Helper()
	stored := func(limit int32) sql.NullInt32 { return sql.NullInt32{Int32: limit, Valid: limit > 0} }
	_, err := fdb.UpsertChatOrganizationRunawaySettings(chatdTestContext(t), forkdb.UpsertChatOrganizationRunawaySettingsParams{
		OrganizationID:           organizationID,
		Mode:                     sql.NullString{String: string(codersdk.ForkRunawayModeOff), Valid: true},
		MaxChatsPerRootChat:      stored(chats.perRootChat),
		MaxChatsPerUser:          stored(chats.perUser),
		MaxWorkspacesPerRootChat: stored(workspaces.perRootChat),
		MaxWorkspacesPerUser:     stored(workspaces.perUser),
	})
	require.NoError(t, err)
}

// otherRoot returns another root chat that ownerID started.
func (f creationLimitFixture) otherRoot(t *testing.T, ownerID uuid.UUID) database.Chat {
	t.Helper()
	return dbgen.Chat(t, f.db, database.Chat{OrganizationID: f.root.OrganizationID, OwnerID: ownerID, LastModelConfigID: f.root.LastModelConfigID})
}

func (f creationLimitFixture) mustSpawn(t *testing.T, parent database.Chat) database.Chat {
	t.Helper()
	child, err := f.spawn(t, parent, childSubagentChatOptions{})
	require.NoError(t, err)
	return child
}

func (f creationLimitFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := f.sqlDB.ExecContext(chatdTestContext(t), query, args...)
	require.NoError(t, err)
}

// requireRefused spawns a child of parent, requires that scope refuses it with
// limit, and returns the result.
func (f creationLimitFixture) requireRefused(t *testing.T, parent database.Chat, scope string, limit int) string {
	t.Helper()
	metric := f.server.creationGuard.limited.WithLabelValues(creationKindChat, scope)
	limited := promtest.ToFloat64(metric)
	resp := runSpawnAgentTool(chatdTestContext(t), t, f.server, parent, spawnAgentArgs{Type: subagentTypeGeneral, Prompt: "do the work"})
	require.True(t, resp.IsError, resp.Content)
	spawnFailureWant{"creation_limit", false, "", float64(limit), "Do not retry before then."}.require(t, resp.Content)
	require.InDelta(t, limited+1, promtest.ToFloat64(metric), 0)
	return resp.Content
}

func TestForkChatCreationLimits(t *testing.T) {
	t.Parallel()

	for name, experiments := range map[string]codersdk.Experiments{
		"PerRootChat":       nil,
		"PerRootChatNested": {codersdk.ExperimentForkNestedSubagents},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCreationLimitFixture(t, creationLimits{perRootChat: 2, perUser: 100}, experiments...)
			oldest := f.mustSpawn(t, f.root)
			parent := f.root
			if len(experiments) > 0 {
				parent = oldest
			}
			newest := f.mustSpawn(t, parent)
			f.exec(t, setAge, oldest.ID, "50 minutes")
			f.exec(t, setAge, newest.ID, "20 minutes")

			text := f.requireRefused(t, f.root, creationScopeRootChat, 2)
			require.NoError(t, f.sqlDB.QueryRowContext(chatdTestContext(t), `SELECT created_at FROM chats WHERE id = $1`, oldest.ID).Scan(&oldest.CreatedAt))
			require.Contains(t, text, "This chat and its subagents created 2 chats in the last hour, the most allowed. The next one is possible at "+
				oldest.CreatedAt.UTC().Truncate(time.Minute).Add(61*time.Minute).Format("15:04")+" UTC.")
			// With nested subagents, the parent is a child here.
			f.requireRefused(t, parent, creationScopeRootChat, 2)

			// Another family of the user has its own count.
			f.mustSpawn(t, f.otherRoot(t, f.root.OwnerID))
			// An archived chat still counts until it is an hour old.
			f.exec(t, archive, newest.ID)
			f.requireRefused(t, f.root, creationScopeRootChat, 2)
			f.exec(t, setAge, newest.ID, "61 minutes")
			f.mustSpawn(t, f.root)
			f.requireRefused(t, f.root, creationScopeRootChat, 2)
		})
	}

	t.Run("PerUser", func(t *testing.T) {
		t.Parallel()
		f := newCreationLimitFixture(t, creationLimits{perRootChat: 100, perUser: 2})
		// The two chats that the person started do not count.
		f.mustSpawn(t, f.root)
		f.mustSpawn(t, f.otherRoot(t, f.root.OwnerID))
		require.Contains(t, f.requireRefused(t, f.root, "user", 2), "The agents and automations of this user created 2 chats")

		// Another user and another organization have their own count.
		f.mustSpawn(t, f.otherRoot(t, dbgen.User(t, f.db, database.User{}).ID))
		require.NoError(t, f.server.creationGuard.checkChat(chatdTestContext(t), f.db, forkdb.GetChatCreationLimitHitParams{OrganizationID: uuid.New(), OwnerID: f.root.OwnerID}))
	})

	t.Run("NamesTheLimitThatBlocksLonger", func(t *testing.T) {
		t.Parallel()
		f := newCreationLimitFixture(t, creationLimits{perRootChat: 1, perUser: 2})
		f.exec(t, setAge, f.mustSpawn(t, f.root).ID, "50 minutes")
		f.mustSpawn(t, f.otherRoot(t, f.root.OwnerID))
		setCreationLimits(t, f.fdb, f.root.OrganizationID, creationLimits{perRootChat: 1, perUser: 1}, creationLimits{})
		f.requireRefused(t, f.root, "user", 1)
	})

	t.Run("FailedSpawnDoesNotCount", func(t *testing.T) {
		t.Parallel()
		f := newCreationLimitFixture(t, creationLimits{perRootChat: 1, perUser: 1}, codersdk.ExperimentForkNestedSubagents)
		child := f.mustSpawn(t, f.root)
		// startSubagentWorkspace archives a child that gets no workspace.
		f.exec(t, `UPDATE chatd.chat_subagents SET isolation = 'workspace' WHERE chat_id = $1`, child.ID)
		f.requireRefused(t, f.root, creationScopeRootChat, 1)
		f.exec(t, archive, child.ID)
		child = f.mustSpawn(t, f.root)
		f.exec(t, `UPDATE chatd.chat_subagents SET isolation = 'workspace', workspace_id = $2 WHERE chat_id = $1`, child.ID, f.root.WorkspaceID)
		f.exec(t, archive, child.ID)
		f.requireRefused(t, f.root, creationScopeRootChat, 1)
	})

	t.Run("ReplayCountsOnce", func(t *testing.T) {
		t.Parallel()
		f := newCreationLimitFixture(t, creationLimits{perRootChat: 2, perUser: 2}, codersdk.ExperimentForkNestedSubagents)
		ctx := chatdTestContext(t)
		tools, err := f.server.subagentTools(ctx, func() database.Chat { return f.root }, f.root.LastModelConfigID)
		require.NoError(t, err)
		tools, err = f.server.appendForkTools(ctx, tools, f.root, f.root.LastModelConfigID)
		require.NoError(t, err)
		spawn := func(callID uuid.UUID) string {
			resp, err := findToolByName(tools, spawnAgentToolName).Run(workspacesdk.WithToolCallID(ctx, callID),
				fantasy.ToolCall{Input: `{"type":"general","prompt":"do the work"}`})
			require.NoError(t, err)
			return requireSpawnAgentResponse(t, resp).ChatID
		}
		callID := uuid.New()
		first := spawn(callID)
		require.Equal(t, first, spawn(callID))
		spawn(uuid.New())
		// The limit is hit, and the replay still returns its child.
		require.Equal(t, first, spawn(callID))
		f.requireRefused(t, f.root, creationScopeRootChat, 2)

		// Two runs of one call can both miss the child. The one that inserts
		// second must see that the child exists, and not the limit.
		_, err = f.server.createChildSubagentChatWithOptions(ctx, f.root, "do the work", "",
			childSubagentChatOptions{fork: &forkChildChatOverrides{chatID: uuid.MustParse(first)}})
		require.True(t, database.IsUniqueViolation(err, database.UniqueChatsPkey), err)
	})

	// The third step of a run is refused. The run ends with the error and
	// does not try again.
	t.Run("Workflow", func(t *testing.T) {
		t.Parallel()
		f := newForkWorkflowFixture(t)
		ctx := chatdTestContext(t)
		parent := f.parentStatus(ctx, t, database.ChatStatusRunning)
		f.server.creationGuard = newForkCreationGuard(codersdk.Experiments{codersdk.ExperimentForkRunawayGuard}, nil)
		fdb, err := forkdb.From(f.db)
		require.NoError(t, err)
		setCreationLimits(t, fdb, parent.OrganizationID, creationLimits{perRootChat: 2, perUser: 100}, creationLimits{})
		run := f.start(ctx, t, parent, runWorkflowArgs{Script: `
def main(args):
    agent("One.")
    spawn("Two.")
    agent("Three. A script cannot catch the error.")
    return {}
`})
		f.report(ctx, t, f.steps(ctx, t, run, 1)[0].ChatID, `{"text":"done"}`)
		res := run.await(ctx, testutil.WaitLong)
		require.Equal(t, workflowStatusFailed, res.Status)
		require.Contains(t, res.Error, "This chat and its subagents created 2 chats in the last hour, the most allowed.")
		require.Len(t, res.Steps, 2)
		require.Equal(t, stepStatusReported, res.Steps[0].Status)
		require.Equal(t, stepStatusFailed, res.Steps[1].Status)
		require.InDelta(t, 1, promtest.ToFloat64(f.server.creationGuard.limited), 0, "one refusal, no retry")
	})

	t.Run("Automation", func(t *testing.T) {
		t.Parallel()
		f := newCreationLimitFixture(t, creationLimits{perRootChat: 100, perUser: 2})
		ctx := chatdTestContext(t)
		f.server.automationsEnabled = func(context.Context, uuid.UUID) bool { return true }
		automation := dbgen.ChatAutomation(t, f.db, database.ChatAutomation{
			OrganizationID: f.root.OrganizationID, OwnerID: f.root.OwnerID, Enabled: true,
			TargetMode:           database.ChatAutomationTargetModeNewChat,
			NewChatModelConfigID: uuid.NullUUID{UUID: f.root.LastModelConfigID, Valid: true},
		})
		f.mustSpawn(t, f.root)
		_, err := f.server.RunAutomationNow(ctx, automation)
		require.NoError(t, err)
		result, err := f.server.RunAutomationNow(ctx, automation)
		require.NoError(t, err)
		require.Equal(t, AutomationRunResult{Outcome: database.ChatAutomationRunOutcomeRefused, Reason: "creation_limit"}, result)
		f.requireRefused(t, f.root, "user", 2)
	})
}

// TestForkChatCreationLimitConcurrent holds the creation lock until spawns of
// two families wait for it at one below the limit. Exactly one may pass.
func TestForkChatCreationLimitConcurrent(t *testing.T) {
	t.Parallel()
	const spawns = 4
	f := newCreationLimitFixture(t, creationLimits{perRootChat: 100, perUser: 2}, codersdk.ExperimentForkNestedSubagents)
	f.server.chatLimits.Fork.MaxLiveSubagentsPerFamily = 100
	ctx := chatdTestContext(t)
	f.mustSpawn(t, f.root)
	roots := []database.Chat{f.root, f.otherRoot(t, f.root.OwnerID)}
	lockID := creationLockID(creationKindChat, f.root.OrganizationID, f.root.OwnerID)
	errs := make(chan error, spawns)
	require.NoError(t, f.db.InTx(func(tx database.Store) error {
		require.NoError(t, tx.AcquireLock(ctx, lockID))
		for i := range spawns {
			go func() {
				_, err := f.server.createChildSubagentChatWithOptions(ctx, roots[i%2], "do the work", "", childSubagentChatOptions{})
				errs <- err
			}()
		}
		// Spawns of one family queue at its family lock, so one spawn per
		// family reaches the creation lock.
		testutil.Eventually(ctx, t, func(ctx context.Context) bool {
			waiting, err := advisoryLockWaiters(ctx, f.sqlDB, lockID)
			return err == nil && waiting == len(roots)
		}, testutil.IntervalFast, "the spawns wait for the creation lock")
		// Another user's spawn waits neither for this user nor for the
		// capacity admission lock, so spawns cannot deadlock with admission.
		require.NoError(t, tx.AcquireLock(ctx, database.LockIDChatCapacityAdmission))
		f.mustSpawn(t, f.otherRoot(t, dbgen.User(t, f.db, database.User{}).ID))
		return nil
	}, nil))

	passed := 0
	for range spawns {
		if err := testutil.TryReceive(ctx, t, errs); err == nil {
			passed++
		} else {
			require.ErrorContains(t, err, "created 2 chats in the last hour")
		}
	}
	require.Equal(t, 1, passed)
}

// TestForkCreationLimitsOff requires that a spawn takes no lock and runs no
// query of the limits while the experiment is off.
func TestForkCreationLimitsOff(t *testing.T) {
	t.Parallel()
	f := newNestedSubagentsFixture(t, codersdk.Experiments{codersdk.ExperimentForkNestedSubagents}, Limits{})
	ctx := chatdTestContext(t)
	require.Nil(t, f.server.creationGuard.beforeSubagentInsert(ctx, uuid.New(), f.root))
	// An automation run calls checkChat. Any query would panic without a store.
	require.NoError(t, f.server.creationGuard.checkChat(ctx, nil, forkdb.GetChatCreationLimitHitParams{}))
	require.NoError(t, f.db.InTx(func(tx database.Store) error {
		require.NoError(t, tx.AcquireLock(ctx, creationLockID(creationKindChat, f.root.OrganizationID, f.root.OwnerID)))
		_, err := f.spawn(t, f.root, childSubagentChatOptions{})
		return err
	}, nil))
}

// TestForkRunawaySettingsActor reads the settings on a store that checks
// permissions, for a chat owner who cannot read them.
func TestForkRunawaySettingsActor(t *testing.T) {
	t.Parallel()
	f := newCreationLimitFixture(t, creationLimits{perRootChat: 1})
	f.mustSpawn(t, f.root)
	orgID := f.root.OrganizationID
	store := dbauthz.New(f.db, rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry()), testutil.Logger(t), nil)
	//nolint:gocritic // The test needs an actor with only the roles of a chat owner.
	ctx := dbauthz.As(testutil.Context(t, testutil.WaitLong), rbac.Subject{
		ID:    f.root.OwnerID.String(),
		Type:  rbac.SubjectTypeUser,
		Roles: rbac.RoleIdentifiers{rbac.RoleMember(), rbac.ScopedRoleAgentsAccess(orgID)},
		Scope: rbac.ScopeAll,
	})
	fdb, err := forkdb.From(store)
	require.NoError(t, err)
	_, err = fdb.GetChatOrganizationRunawaySettings(ctx, orgID)
	require.True(t, dbauthz.IsNotAuthorizedError(err), err)

	limited, ok := errors.AsType[*creationLimitError](f.server.creationGuard.checkChat(ctx, store, forkdb.GetChatCreationLimitHitParams{
		OrganizationID: orgID, OwnerID: f.root.OwnerID, RootChatID: uuid.NullUUID{UUID: f.root.ID, Valid: true},
	}))
	require.True(t, ok)
	require.Equal(t, 1, limited.limit)

	// The fixture stores the mode off. The default is observe.
	guard := newForkRunawayGuard(testutil.Logger(t), store, codersdk.Experiments{codersdk.ExperimentForkRunawayGuard}, prometheus.NewRegistry())
	var tracker runawayTracker
	tracker.observe(ctx, guard, 1, f.root, nil)
	require.Equal(t, codersdk.ForkRunawayModeOff, tracker.settings.Mode)
}
