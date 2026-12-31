package dbauthz_test

// This file is fork code: it tests the authorization of the fork queries in
// fork_forkdb.go like MethodTestSuite tests upstream's queries. See
// ../migrations/chatdmig/README.md#fork-queries.

import (
	"context"
	"database/sql"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/brianvoe/gofakeit/v7"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbmock"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/database/forkdb/forkdbmock"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/rbac/rbactest"
	"github.com/coder/coder/v2/coderd/rbac/rolestore"
	"github.com/coder/coder/v2/testutil"
)

func init() {
	// forkdb.From calls these to reach the fork queries, which
	// TestForkQuerier tests.
	skipMethods["ForkUnwrap"] = "Not relevant"
	skipMethods["ForkWrap"] = "Not relevant"
}

// forkMethodCase gets the upstream store too, because a fork query of a
// chat-owned table loads the chat from it to authorize.
type forkMethodCase func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects)

// TestForkQuerier runs the checks of MethodTestSuite.SubtestWithDB on every
// fork query: it fails when the actor may not run the query or is missing,
// and it asserts the exact RBAC checks on success.
func TestForkQuerier(t *testing.T) {
	t.Parallel()

	cases := map[string]forkMethodCase{
		"AcquireSharedLock": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			fdb.EXPECT().AcquireSharedLock(gomock.Any(), int64(database.LockIDChatCapacityAdmission)).Return(nil).AnyTimes()
			check.Args(int64(database.LockIDChatCapacityAdmission)).Asserts(rbac.ResourceChat, policy.ActionRead).Returns()
		},
		"GetChatCreationLimitHit": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.GetChatCreationLimitHitParams{})
			row := testutil.Fake(t, faker, forkdb.GetChatCreationLimitHitRow{})
			fdb.EXPECT().GetChatCreationLimitHit(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID), policy.ActionRead).Returns(row)
		},
		"GetChatWorkspaceCreationLimitHit": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.GetChatWorkspaceCreationLimitHitParams{})
			row := testutil.Fake(t, faker, forkdb.GetChatWorkspaceCreationLimitHitRow{})
			fdb.EXPECT().GetChatWorkspaceCreationLimitHit(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID), policy.ActionRead).Returns(row)
		},
		"InsertChatWorkspaceCreation": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.InsertChatWorkspaceCreationParams{})
			fdb.EXPECT().InsertChatWorkspaceCreation(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID), policy.ActionUpdate).Returns()
		},
		"InsertChatSafetyPause": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.InsertChatSafetyPauseParams{ChatID: chat.ID}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertChatSafetyPause(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"EndChatSafetyPause": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.EndChatSafetyPauseParams{ChatID: chat.ID}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().EndChatSafetyPause(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"CountLiveSubagentsInFamily": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().CountLiveSubagentsInFamily(gomock.Any(), chat.ID).Return(int64(3), nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(int64(3))
		},
		"GetSubagentCapacityCounts": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := forkdb.GetSubagentCapacityCountsParams{CandidateIds: []uuid.UUID{uuid.New(), uuid.New()}, AwaitingOnly: true, StaleSeconds: 30}
			rows := []forkdb.GetSubagentCapacityCountsRow{{ChatID: arg.CandidateIds[0], ActiveFamilyCount: 1}}
			fdb.EXPECT().GetSubagentCapacityCounts(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionRead).Returns(rows)
		},
		"GetChatOrganizationRunawaySettings": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			settings := testutil.Fake(t, faker, forkdb.ChatOrganizationRunawaySetting{})
			fdb.EXPECT().GetChatOrganizationRunawaySettings(gomock.Any(), settings.OrganizationID).Return(settings, nil).AnyTimes()
			check.Args(settings.OrganizationID).
				Asserts(rbac.ResourceChatModelConfig.InOrg(settings.OrganizationID), policy.ActionRead).
				Returns(settings)
		},
		"UpsertChatOrganizationRunawaySettings": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			settings := testutil.Fake(t, faker, forkdb.ChatOrganizationRunawaySetting{})
			arg := forkdb.UpsertChatOrganizationRunawaySettingsParams{OrganizationID: settings.OrganizationID, Mode: settings.Mode}
			fdb.EXPECT().UpsertChatOrganizationRunawaySettings(gomock.Any(), arg).Return(settings, nil).AnyTimes()
			check.Args(arg).
				Asserts(rbac.ResourceChatModelConfig.InOrg(settings.OrganizationID), policy.ActionUpdate).
				Returns(settings)
		},
		"GetChatOrganizationSubagentLimits": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			limits := testutil.Fake(t, faker, forkdb.ChatOrganizationSubagentLimit{})
			fdb.EXPECT().GetChatOrganizationSubagentLimits(gomock.Any(), limits.OrganizationID).Return(limits, nil).AnyTimes()
			check.Args(limits.OrganizationID).
				Asserts(rbac.ResourceChatModelConfig.InOrg(limits.OrganizationID), policy.ActionRead).
				Returns(limits)
		},
		"GetChatOrganizationTokenBudget": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			setting := testutil.Fake(t, faker, forkdb.ChatOrganizationTokenBudget{})
			fdb.EXPECT().GetChatOrganizationTokenBudget(gomock.Any(), setting.OrganizationID).Return(setting, nil).AnyTimes()
			check.Args(setting.OrganizationID).
				Asserts(rbac.ResourceChatModelConfig.InOrg(setting.OrganizationID), policy.ActionRead).
				Returns(setting)
		},
		"UpsertChatOrganizationTokenBudget": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			setting := testutil.Fake(t, faker, forkdb.ChatOrganizationTokenBudget{})
			arg := forkdb.UpsertChatOrganizationTokenBudgetParams{OrganizationID: setting.OrganizationID, Strategy: setting.Strategy, Fallback: setting.Fallback}
			fdb.EXPECT().UpsertChatOrganizationTokenBudget(gomock.Any(), arg).Return(setting, nil).AnyTimes()
			check.Args(arg).
				Asserts(rbac.ResourceChatModelConfig.InOrg(setting.OrganizationID), policy.ActionUpdate).
				Returns(setting)
		},
		"GetChatOrganizationWakeupCaps": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			caps := testutil.Fake(t, faker, forkdb.ChatOrganizationWakeupCap{})
			fdb.EXPECT().GetChatOrganizationWakeupCaps(gomock.Any(), caps.OrganizationID).Return(caps, nil).AnyTimes()
			check.Args(caps.OrganizationID).
				Asserts(rbac.ResourceChatModelConfig.InOrg(caps.OrganizationID), policy.ActionRead).
				Returns(caps)
		},
		"UpsertChatOrganizationWakeupCaps": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			caps := testutil.Fake(t, faker, forkdb.ChatOrganizationWakeupCap{})
			arg := forkdb.UpsertChatOrganizationWakeupCapsParams{OrganizationID: caps.OrganizationID, MaxChatRunsPerDay: caps.MaxChatRunsPerDay}
			fdb.EXPECT().UpsertChatOrganizationWakeupCaps(gomock.Any(), arg).Return(caps, nil).AnyTimes()
			check.Args(arg).
				Asserts(rbac.ResourceChatModelConfig.InOrg(caps.OrganizationID), policy.ActionUpdate).
				Returns(caps)
		},
		"UpsertChatOrganizationSubagentLimits": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			limits := testutil.Fake(t, faker, forkdb.ChatOrganizationSubagentLimit{})
			arg := forkdb.UpsertChatOrganizationSubagentLimitsParams{OrganizationID: limits.OrganizationID, MaxDepth: limits.MaxDepth}
			fdb.EXPECT().UpsertChatOrganizationSubagentLimits(gomock.Any(), arg).Return(limits, nil).AnyTimes()
			check.Args(arg).
				Asserts(rbac.ResourceChatModelConfig.InOrg(limits.OrganizationID), policy.ActionUpdate).
				Returns(limits)
		},
		"GetChatSubagentByChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			sub := testutil.Fake(t, faker, forkdb.ChatSubagent{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatSubagentByChatID(gomock.Any(), chat.ID).Return(sub, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(sub)
		},
		"GetChatSubagentTypesByChatIDs": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			rows := []forkdb.GetChatSubagentTypesByChatIDsRow{testutil.Fake(t, faker, forkdb.GetChatSubagentTypesByChatIDsRow{})}
			ids := []uuid.UUID{rows[0].ChatID}
			fdb.EXPECT().GetChatSubagentTypesByChatIDs(gomock.Any(), ids).Return(rows, nil).AnyTimes()
			check.Args(ids).Asserts(rbac.ResourceSystem, policy.ActionRead).Returns(rows)
		},
		"GetChatActivityByChatIDs": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			rows := []forkdb.GetChatActivityByChatIDsRow{testutil.Fake(t, faker, forkdb.GetChatActivityByChatIDsRow{})}
			ids := []uuid.UUID{rows[0].ChatID}
			fdb.EXPECT().GetChatActivityByChatIDs(gomock.Any(), ids).Return(rows, nil).AnyTimes()
			check.Args(ids).Asserts(rbac.ResourceSystem, policy.ActionRead).Returns(rows)
		},
		"GetChatFamilyActivity": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			rows := []forkdb.GetChatFamilyActivityRow{testutil.Fake(t, faker, forkdb.GetChatFamilyActivityRow{})}
			fdb.EXPECT().GetChatFamilyActivity(gomock.Any(), rows[0].ChatID).Return(rows, nil).AnyTimes()
			check.Args(rows[0].ChatID).Asserts(rbac.ResourceSystem, policy.ActionRead).Returns(rows)
		},
		"GetChatSubagentsByParentChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			subs := []forkdb.ChatSubagent{testutil.Fake(t, faker, forkdb.ChatSubagent{})}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatSubagentsByParentChatID(gomock.Any(), chat.ID).Return(subs, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(subs)
		},
		"GetChatIDsByMCPServerConfigID": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			id, chatIDs := uuid.New(), []uuid.UUID{uuid.New()}
			fdb.EXPECT().GetChatIDsByMCPServerConfigID(gomock.Any(), id).Return(chatIDs, nil).AnyTimes()
			check.Args(id).Asserts(rbac.ResourceSystem, policy.ActionRead).Returns(chatIDs)
		},
		"GetChatSubtreeIDs": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			rows := []forkdb.GetChatSubtreeIDsRow{testutil.Fake(t, faker, forkdb.GetChatSubtreeIDsRow{})}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatSubtreeIDs(gomock.Any(), chat.ID).Return(rows, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(rows)
		},
		"GetDescendantChatsByRootIDs": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			child := testutil.Fake(t, faker, forkdb.ChatsExpanded{})
			grandchild := testutil.Fake(t, faker, forkdb.ChatsExpanded{ParentChatID: uuid.NullUUID{UUID: child.ID, Valid: true}})
			arg := forkdb.GetDescendantChatsByRootIDsParams{RootIds: []uuid.UUID{uuid.New()}, Archived: sql.NullBool{Bool: false, Valid: true}, MaxDepth: 64}
			rows := []forkdb.GetDescendantChatsByRootIDsRow{{ChatsExpanded: child}, {ChatsExpanded: grandchild, HasUnread: true}}
			fdb.EXPECT().GetDescendantChatsByRootIDs(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(child.Chat(), policy.ActionRead, grandchild.Chat(), policy.ActionRead).Returns(rows)
		},
		"GetChatTodosByChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			todos := testutil.Fake(t, faker, forkdb.ChatTodo{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatTodosByChatID(gomock.Any(), chat.ID).Return(todos, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(todos)
		},
		"DeleteChatNote": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.DeleteChatNoteParams{ChatID: chat.ID, Path: "checkpoint.md", CallID: uuid.NullUUID{UUID: uuid.New(), Valid: true}}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteChatNote(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(1))
		},
		"GetChatNote": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.GetChatNoteParams{ChatID: chat.ID, Path: "checkpoint.md"}
			note := testutil.Fake(t, faker, forkdb.ChatNote{ChatID: chat.ID, Path: arg.Path})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatNote(gomock.Any(), arg).Return(note, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(note)
		},
		"GetChatNoteCall": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.GetChatNoteCallParams{ID: uuid.New(), ChatID: chat.ID}
			call := testutil.Fake(t, faker, forkdb.ChatNoteCall{ID: arg.ID, ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatNoteCall(gomock.Any(), arg).Return(call, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(call)
		},
		"InsertChatNestedCall": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.InsertChatNestedCallParams{RequestID: uuid.New(), ChatID: chat.ID, OrganizationID: chat.OrganizationID, AssistantMessageID: 7, ToolID: "coder:list", State: "started"}
			call := testutil.Fake(t, faker, forkdb.ChatNestedCall{RequestID: arg.RequestID, ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertChatNestedCall(gomock.Any(), arg).Return(call, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(call)
		},
		"GetChatNestedCall": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.GetChatNestedCallParams{RequestID: uuid.New(), ChatID: chat.ID}
			call := testutil.Fake(t, faker, forkdb.ChatNestedCall{RequestID: arg.RequestID, ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatNestedCall(gomock.Any(), arg).Return(call, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(call)
		},
		"GetChatNestedCallForUpdate": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.GetChatNestedCallForUpdateParams{RequestID: uuid.New(), ChatID: chat.ID}
			call := testutil.Fake(t, faker, forkdb.ChatNestedCall{RequestID: arg.RequestID, ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatNestedCallForUpdate(gomock.Any(), arg).Return(call, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(call)
		},
		"UpdateChatNestedCall": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.UpdateChatNestedCallParams{RequestID: uuid.New(), ChatID: chat.ID, State: "completed", Fence: 1, NewFence: 1}
			call := testutil.Fake(t, faker, forkdb.ChatNestedCall{RequestID: arg.RequestID, ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().UpdateChatNestedCall(gomock.Any(), arg).Return(call, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(call)
		},
		"RecordChatNestedCallAdmission": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.RecordChatNestedCallAdmissionParams{RequestID: uuid.New(), ChatID: chat.ID, Fence: 1, Rewritten: true, RewrittenBy: "pre_tool_use", Input: sql.NullString{String: `{"path":"/"}`, Valid: true}, InputBytes: 12}
			row := forkdb.RecordChatNestedCallAdmissionRow{RequestID: arg.RequestID}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().RecordChatNestedCallAdmission(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(row)
		},
		"ClearChatNestedCallRewrite": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.ClearChatNestedCallRewriteParams{RequestID: uuid.New(), ChatID: chat.ID, Fence: 2}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().ClearChatNestedCallRewrite(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(1))
		},
		"GetChatNestedCallEffectiveInput": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.GetChatNestedCallEffectiveInputParams{RequestID: uuid.New(), ChatID: chat.ID}
			row := testutil.Fake(t, faker, forkdb.ChatNestedCallEffectiveInput{RequestID: arg.RequestID, ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatNestedCallEffectiveInput(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(row)
		},
		"InsertChatClientPendingCall": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.InsertChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: 7, ProviderCallID: "call_1", ToolName: "coder_navigate", Args: `{"path":"/"}`}
			row := testutil.Fake(t, faker, forkdb.ChatClientPendingCall{ChatID: chat.ID, AssistantMessageID: 7})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertChatClientPendingCall(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(row)
		},
		"GetChatClientPendingCall": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.GetChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: 7}
			row := testutil.Fake(t, faker, forkdb.ChatClientPendingCall{ChatID: chat.ID, AssistantMessageID: 7})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatClientPendingCall(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(row)
		},
		"DeleteChatClientPendingCall": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.DeleteChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: 7, ProviderCallID: "call_1"}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteChatClientPendingCall(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(1))
		},
		"DeleteChatClientPendingCalls": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteChatClientPendingCalls(gomock.Any(), chat.ID).Return(int64(2), nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionUpdate).Returns(int64(2))
		},
		"InsertChatClientPendingMarker": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.InsertChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: 7, ProviderCallID: "call_1", OriginalInputDigest: make([]byte, 32)}
			row := testutil.Fake(t, faker, forkdb.ChatClientPendingMarker{ChatID: chat.ID, AssistantMessageID: 7})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertChatClientPendingMarker(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(row)
		},
		"GetChatClientPendingMarker": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.GetChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: 7}
			row := testutil.Fake(t, faker, forkdb.ChatClientPendingMarker{ChatID: chat.ID, AssistantMessageID: 7})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatClientPendingMarker(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(row)
		},
		"ClaimChatClientPendingMarkerPost": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.ClaimChatClientPendingMarkerPostParams{PostClaimID: uuid.New(), ChatID: chat.ID, AssistantMessageID: 7, ProviderCallID: "call_1", OriginalInputDigest: make([]byte, 32)}
			row := testutil.Fake(t, faker, forkdb.ChatClientPendingMarker{ChatID: chat.ID, AssistantMessageID: 7, PostClaimID: uuid.NullUUID{UUID: arg.PostClaimID, Valid: true}})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().ClaimChatClientPendingMarkerPost(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(row)
		},
		"DeleteChatClientPendingMarker": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.DeleteChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: 7, ProviderCallID: "call_1"}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteChatClientPendingMarker(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(1))
		},
		"DeleteChatClientPendingMarkers": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteChatClientPendingMarkers(gomock.Any(), chat.ID).Return(int64(2), nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionUpdate).Returns(int64(2))
		},
		"AppendChatNestedCallEvent": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.AppendChatNestedCallEventParams{ChatID: chat.ID, RequestID: uuid.New(), Seq: 1, State: "started", Fence: 1}
			event := testutil.Fake(t, faker, forkdb.ChatNestedCallEvent{ChatID: chat.ID, RequestID: arg.RequestID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().AppendChatNestedCallEvent(gomock.Any(), arg).Return(event, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(event)
		},
		"GetChatNestedCallCursor": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatNestedCallCursor(gomock.Any(), chat.ID).Return(int64(3), nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(int64(3))
		},
		"ListChatNestedCalls": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.ListChatNestedCallsParams{ChatID: chat.ID, LimitCount: 100}
			calls := []forkdb.ChatNestedCall{testutil.Fake(t, faker, forkdb.ChatNestedCall{ChatID: chat.ID})}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().ListChatNestedCalls(gomock.Any(), arg).Return(calls, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(calls)
		},
		"ListChatNestedCallTouchedPaths": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.ListChatNestedCallTouchedPathsParams{ChatID: chat.ID, AssistantMessageIds: []int64{1}, ProviderCallIds: []string{"call-1"}}
			paths := [][]string{{"/w/a.go"}}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().ListChatNestedCallTouchedPaths(gomock.Any(), arg).Return(paths, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(paths)
		},
		"ListChatNestedCallEvents": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.ListChatNestedCallEventsParams{ChatID: chat.ID, AfterSeq: 2, LimitCount: 100}
			events := []forkdb.ChatNestedCallEvent{testutil.Fake(t, faker, forkdb.ChatNestedCallEvent{ChatID: chat.ID})}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().ListChatNestedCallEvents(gomock.Any(), arg).Return(events, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(events)
		},
		"ListChatNestedCallsLeaseExpired": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := forkdb.ListChatNestedCallsLeaseExpiredParams{Now: dbtime.Now(), LimitCount: 100}
			calls := []forkdb.ChatNestedCall{testutil.Fake(t, faker, forkdb.ChatNestedCall{})}
			fdb.EXPECT().ListChatNestedCallsLeaseExpired(gomock.Any(), arg).Return(calls, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionRead).Returns(calls)
		},
		"PurgeChatNestedCallPayloads": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			arg := forkdb.PurgeChatNestedCallPayloadsParams{Before: dbtime.Now(), LimitCount: 1000}
			fdb.EXPECT().PurgeChatNestedCallPayloads(gomock.Any(), arg).Return(int64(5), nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionDelete).Returns(int64(5))
		},
		"ChatHistoryResultRowsToOmit": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.ChatHistoryResultRowsToOmitParams{ChatID: chat.ID, ToolIds: []string{"builtin:read_chat_transcript"}}
			ids := []int64{1}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().ChatHistoryResultRowsToOmit(gomock.Any(), arg).Return(ids, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(ids)
		},
		"ListChatHistoryRows": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			rows := []forkdb.ListChatHistoryRowsRow{{ID: 1, Role: "user", Visibility: "both", CreatedAt: dbtime.Now()}}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().ListChatHistoryRows(gomock.Any(), chat.ID).Return(rows, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(rows)
		},
		"SearchChatHistory": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.SearchChatHistoryParams{ChatID: chat.ID, Needle: "needle", LimitCount: 20}
			rows := []forkdb.SearchChatHistoryRow{{ID: 1, Role: "user", CreatedAt: dbtime.Now()}}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().SearchChatHistory(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(rows)
		},
		"ClaimDueChatRecallCursor": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.ClaimDueChatRecallCursorParams{})
			row := testutil.Fake(t, faker, forkdb.ClaimDueChatRecallCursorRow{})
			fdb.EXPECT().ClaimDueChatRecallCursor(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionUpdate).Returns(row)
		},
		"DeleteChatRecallChunk": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.DeleteChatRecallChunkParams{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteChatRecallChunk(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"DeleteChatRecallChunksByChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteChatRecallChunksByChatID(gomock.Any(), chat.ID).Return(nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"DeleteChatRecallChunksByOrganizationID": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			organizationID := uuid.New()
			fdb.EXPECT().DeleteChatRecallChunksByOrganizationID(gomock.Any(), organizationID).Return(nil).AnyTimes()
			check.Args(organizationID).Asserts(rbac.ResourceChatModelConfig.InOrg(organizationID), policy.ActionUpdate).Returns()
		},
		"DeleteChatRecallSettings": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			organizationID := uuid.New()
			fdb.EXPECT().DeleteChatRecallSettings(gomock.Any(), organizationID).Return(nil).AnyTimes()
			check.Args(organizationID).Asserts(rbac.ResourceChatModelConfig.InOrg(organizationID), policy.ActionUpdate).Returns()
		},
		"DeleteStaleChatRecallChunks": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.DeleteStaleChatRecallChunksParams{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteStaleChatRecallChunks(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(1))
		},
		"EnsureChatRecallCursors": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := dbtime.Now()
			fdb.EXPECT().EnsureChatRecallCursors(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionUpdate).Returns(int64(1))
		},
		"FailChatRecallPass": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.FailChatRecallPassParams{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().FailChatRecallPass(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(1))
		},
		"FinishChatRecallPass": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.FinishChatRecallPassParams{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().FinishChatRecallPass(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(1))
		},
		"GetChatRecallChunksByChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			rows := []forkdb.ChatRecallChunk{testutil.Fake(t, faker, forkdb.ChatRecallChunk{})}
			fdb.EXPECT().GetChatRecallChunksByChatID(gomock.Any(), chat.ID).Return(rows, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(rows)
		},
		"GetChatRecallChunksByIDs": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.GetChatRecallChunksByIDsParams{})
			rows := []forkdb.ChatRecallChunk{testutil.Fake(t, faker, forkdb.ChatRecallChunk{})}
			fdb.EXPECT().GetChatRecallChunksByIDs(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID), policy.ActionRead).Returns(rows)
		},
		"GetChatRecallSettings": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			organizationID := uuid.New()
			row := testutil.Fake(t, faker, forkdb.ChatRecallSetting{})
			fdb.EXPECT().GetChatRecallSettings(gomock.Any(), organizationID).Return(row, nil).AnyTimes()
			check.Args(organizationID).Asserts(rbac.ResourceChatModelConfig.InOrg(organizationID), policy.ActionRead).Returns(row)
		},
		"GetChatWakeupPromptsByChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			rows := []string{"check the deploy"}
			fdb.EXPECT().GetChatWakeupPromptsByChatID(gomock.Any(), chat.ID).Return(rows, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(rows)
		},
		"GetLastChatRecallChunk": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			row := testutil.Fake(t, faker, forkdb.ChatRecallChunk{})
			fdb.EXPECT().GetLastChatRecallChunk(gomock.Any(), chat.ID).Return(row, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(row)
		},
		"InsertChatRecallChunk": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.InsertChatRecallChunkParams{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertChatRecallChunk(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"ListChatRecallChats": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.ListChatRecallChatsParams{})
			rows := []forkdb.ListChatRecallChatsRow{testutil.Fake(t, faker, forkdb.ListChatRecallChatsRow{})}
			fdb.EXPECT().ListChatRecallChats(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID), policy.ActionRead).Returns(rows)
		},
		"ListChatRecallChunks": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.ListChatRecallChunksParams{})
			rows := []forkdb.ChatRecallChunk{testutil.Fake(t, faker, forkdb.ChatRecallChunk{})}
			fdb.EXPECT().ListChatRecallChunks(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID), policy.ActionRead).Returns(rows)
		},
		"ListChatRecallExcerpts": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.ListChatRecallExcerptsParams{ChatID: chat.ID})
			rows := []forkdb.ListChatRecallExcerptsRow{testutil.Fake(t, faker, forkdb.ListChatRecallExcerptsRow{})}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().ListChatRecallExcerpts(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(rows)
		},
		"RenewChatRecallLease": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.RenewChatRecallLeaseParams{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().RenewChatRecallLease(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(1))
		},
		"SetChatRecallRemoved": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.SetChatRecallRemovedParams{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().SetChatRecallRemoved(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"UpsertChatRecallSettings": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			organizationID := uuid.New()
			arg := testutil.Fake(t, faker, forkdb.UpsertChatRecallSettingsParams{OrganizationID: organizationID})
			row := testutil.Fake(t, faker, forkdb.ChatRecallSetting{})
			fdb.EXPECT().UpsertChatRecallSettings(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChatModelConfig.InOrg(organizationID), policy.ActionUpdate).Returns(row)
		},
		"ListChatNotes": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			rows := []forkdb.ListChatNotesRow{{Path: "checkpoint.md", Bytes: 4, UpdatedAt: dbtime.Now()}}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().ListChatNotes(gomock.Any(), chat.ID).Return(rows, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(rows)
		},
		"WriteChatNote": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.WriteChatNoteParams{ChatID: chat.ID, Path: "checkpoint.md", Content: "goal", MaxNotes: 20, CallID: uuid.NullUUID{UUID: uuid.New(), Valid: true}}
			note := testutil.Fake(t, faker, forkdb.WriteChatNoteRow{ChatID: chat.ID, Path: arg.Path})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().WriteChatNote(gomock.Any(), arg).Return(note, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(note)
		},
		"GetPendingChatDescendantQuestion": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			question := testutil.Fake(t, faker, forkdb.ChatDescendantQuestion{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetPendingChatDescendantQuestion(gomock.Any(), chat.ID).Return(question, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(question)
		},
		"ListPendingChatDescendantQuestionsByRoot": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			root := testutil.Fake(t, faker, database.Chat{})
			rows := []forkdb.ListPendingChatDescendantQuestionsByRootRow{testutil.Fake(t, faker, forkdb.ListPendingChatDescendantQuestionsByRootRow{})}
			db.EXPECT().GetChatByID(gomock.Any(), root.ID).Return(root, nil).AnyTimes()
			fdb.EXPECT().ListPendingChatDescendantQuestionsByRoot(gomock.Any(), root.ID).Return(rows, nil).AnyTimes()
			check.Args(root.ID).Asserts(root, policy.ActionRead).Returns(rows)
		},
		"RetireChatDescendantQuestion": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.RetireChatDescendantQuestionParams{ChatID: chat.ID, Visible: true, Answers: []string{"call-1: yes"}}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().RetireChatDescendantQuestion(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(1))
		},
		"UpsertChatDescendantQuestion": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.UpsertChatDescendantQuestionParams{ChatID: chat.ID})
			question := testutil.Fake(t, faker, forkdb.ChatDescendantQuestion{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().UpsertChatDescendantQuestion(gomock.Any(), arg).Return(question, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(question)
		},
		"InsertChatSecretAnswer": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.InsertChatSecretAnswerParams{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertChatSecretAnswer(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"GetChatSecretAnswersByChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			answers := []forkdb.ChatSecretAnswer{testutil.Fake(t, faker, forkdb.ChatSecretAnswer{ChatID: chat.ID})}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatSecretAnswersByChatID(gomock.Any(), chat.ID).Return(answers, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionUpdate).Returns(answers)
		},
		"DeleteChatSecretAnswer": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.DeleteChatSecretAnswerParams{ChatID: chat.ID, ToolCallID: "call_1"}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteChatSecretAnswer(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"DeleteOldChatSecretAnswers": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			fdb.EXPECT().DeleteOldChatSecretAnswers(gomock.Any(), int32(1000)).Return(int64(1), nil).AnyTimes()
			check.Args(int32(1000)).Asserts(rbac.ResourceSystem, policy.ActionDelete).Returns(int64(1))
		},
		"DeleteOldChatWakeupRunCounts": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			fdb.EXPECT().DeleteOldChatWakeupRunCounts(gomock.Any()).Return(int64(2), nil).AnyTimes()
			check.Args().Asserts(rbac.ResourceSystem, policy.ActionDelete).Returns(int64(2))
		},
		"DeleteOldChatWakeups": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			fdb.EXPECT().DeleteOldChatWakeups(gomock.Any(), int32(1000)).Return(int64(3), nil).AnyTimes()
			check.Args(int32(1000)).Asserts(rbac.ResourceSystem, policy.ActionDelete).Returns(int64(3))
		},
		"DeleteOldWorkflowRuns": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			fdb.EXPECT().DeleteOldWorkflowRuns(gomock.Any(), int32(1000)).Return(int64(4), nil).AnyTimes()
			check.Args(int32(1000)).Asserts(rbac.ResourceSystem, policy.ActionDelete).Returns(int64(4))
		},
		"DeleteExpiredPluginLinkCodes": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			fdb.EXPECT().DeleteExpiredPluginLinkCodes(gomock.Any(), int32(1000)).Return(int64(5), nil).AnyTimes()
			check.Args(int32(1000)).Asserts(rbac.ResourceSystem, policy.ActionDelete).Returns(int64(5))
		},
		"LockChatForNoKeyUpdate": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().LockChatForNoKeyUpdate(gomock.Any(), chat.ID).Return(chat.ID, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionUpdate).Returns(chat.ID)
		},
		"InsertChatSubagent": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.InsertChatSubagentParams{ChatID: chat.ID})
			sub := testutil.Fake(t, faker, forkdb.ChatSubagent{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertChatSubagent(gomock.Any(), arg).Return(sub, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(sub)
		},
		"UpdateChatSubagentWorkspaceID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.UpdateChatSubagentWorkspaceIDParams{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().UpdateChatSubagentWorkspaceID(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"UpsertChatTodos": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.UpsertChatTodosParams{ChatID: chat.ID})
			todos := testutil.Fake(t, faker, forkdb.ChatTodo{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().UpsertChatTodos(gomock.Any(), arg).Return(todos, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(todos)
		},
		"InsertChatWakeup": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.InsertChatWakeupParams{ChatID: chat.ID})
			wakeup := testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertChatWakeup(gomock.Any(), arg).Return(wakeup, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(wakeup)
		},
		"GetChatWakeupByID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			wakeup := testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatWakeupByID(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
			check.Args(wakeup.ID).Asserts(chat, policy.ActionRead).Returns(wakeup)
		},
		"GetChatWakeupByIDForUpdate": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			wakeup := testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatWakeupByID(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
			fdb.EXPECT().GetChatWakeupByIDForUpdate(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
			check.Args(wakeup.ID).Asserts(chat, policy.ActionUpdate).Returns(wakeup)
		},
		"ListChatWakeupsByChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			wakeups := []forkdb.ChatWakeup{testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			arg := forkdb.ListChatWakeupsByChatIDParams{ChatID: chat.ID, Statuses: []forkdb.ChatWakeupStatus{forkdb.ChatWakeupStatusActive}}
			fdb.EXPECT().ListChatWakeupsByChatID(gomock.Any(), arg).Return(wakeups, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(wakeups)
		},
		"UpdateChatWakeupStatus": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			wakeup := testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})
			arg := testutil.Fake(t, faker, forkdb.UpdateChatWakeupStatusParams{ID: wakeup.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatWakeupByID(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
			fdb.EXPECT().UpdateChatWakeupStatus(gomock.Any(), arg).Return(wakeup, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(wakeup)
		},
		"CancelChatWakeupsByChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.CancelChatWakeupsByChatIDParams{ChatID: chat.ID})
			wakeups := []forkdb.ChatWakeup{testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().CancelChatWakeupsByChatID(gomock.Any(), arg).Return(wakeups, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(wakeups)
		},
		"ListDueChatWakeups": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := forkdb.ListDueChatWakeupsParams{LimitCount: 10}
			rows := []forkdb.ListDueChatWakeupsRow{{ChatWakeup: testutil.Fake(t, faker, forkdb.ChatWakeup{}), Due: true}}
			fdb.EXPECT().ListDueChatWakeups(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionRead).Returns(rows)
		},
		"ListPausedChatWakeupsByReasons": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := forkdb.ListPausedChatWakeupsByReasonsParams{Reasons: []string{"daily_run_cap"}, LimitCount: 10}
			rows := []forkdb.ChatWakeup{testutil.Fake(t, faker, forkdb.ChatWakeup{})}
			fdb.EXPECT().ListPausedChatWakeupsByReasons(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionRead).Returns(rows)
		},
		"LockActiveChatWakeup": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			wakeup := testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatWakeupByID(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
			fdb.EXPECT().LockActiveChatWakeup(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
			check.Args(wakeup.ID).Asserts(chat, policy.ActionUpdate).Returns(wakeup)
		},
		"UpdateChatWakeupRun": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			wakeup := testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})
			arg := testutil.Fake(t, faker, forkdb.UpdateChatWakeupRunParams{ID: wakeup.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatWakeupByID(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
			fdb.EXPECT().UpdateChatWakeupRun(gomock.Any(), arg).Return(wakeup, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(wakeup)
		},
		"InsertChatWakeupRun": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			wakeup := testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})
			arg := testutil.Fake(t, faker, forkdb.InsertChatWakeupRunParams{WakeupID: wakeup.ID})
			run := testutil.Fake(t, faker, forkdb.ChatWakeupRun{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatWakeupByID(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
			fdb.EXPECT().InsertChatWakeupRun(gomock.Any(), arg).Return(run, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(run)
		},
		"InsertChatWakeupWatch": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			wakeup := testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})
			arg := testutil.Fake(t, faker, forkdb.InsertChatWakeupWatchParams{WakeupID: wakeup.ID})
			watch := testutil.Fake(t, faker, forkdb.ChatWakeupWatch{WakeupID: wakeup.ID, ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatWakeupByID(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
			fdb.EXPECT().InsertChatWakeupWatch(gomock.Any(), arg).Return(watch, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(watch)
		},
		"ListChatWakeupWatchesByWakeupID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			wakeup := testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})
			watches := []forkdb.ChatWakeupWatch{testutil.Fake(t, faker, forkdb.ChatWakeupWatch{WakeupID: wakeup.ID, ChatID: chat.ID})}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatWakeupByID(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
			fdb.EXPECT().ListChatWakeupWatchesByWakeupID(gomock.Any(), wakeup.ID).Return(watches, nil).AnyTimes()
			check.Args(wakeup.ID).Asserts(chat, policy.ActionRead).Returns(watches)
		},
		"ListChatWakeupWatchesByChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			watches := []forkdb.ChatWakeupWatch{testutil.Fake(t, faker, forkdb.ChatWakeupWatch{ChatID: chat.ID})}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			arg := forkdb.ListChatWakeupWatchesByChatIDParams{ChatID: chat.ID, WakeupIds: []uuid.UUID{uuid.New()}}
			fdb.EXPECT().ListChatWakeupWatchesByChatID(gomock.Any(), arg).Return(watches, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(watches)
		},
		"ListOpenChatWakeupWatchesByChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			rows := []forkdb.ListOpenChatWakeupWatchesByChatIDRow{{ChatWakeupWatch: testutil.Fake(t, faker, forkdb.ChatWakeupWatch{ChatID: chat.ID})}}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().ListOpenChatWakeupWatchesByChatID(gomock.Any(), chat.ID).Return(rows, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(rows)
		},
		"ListChildChatIDsWithOpenWakeupWatches": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			parent := testutil.Fake(t, faker, database.Chat{})
			ids := []uuid.UUID{uuid.New()}
			db.EXPECT().GetChatByID(gomock.Any(), parent.ID).Return(parent, nil).AnyTimes()
			fdb.EXPECT().ListChildChatIDsWithOpenWakeupWatches(gomock.Any(), parent.ID).Return(ids, nil).AnyTimes()
			check.Args(parent.ID).Asserts(parent, policy.ActionRead).Returns(ids)
		},
		"ListReadyChatWakeupWatches": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := forkdb.ListReadyChatWakeupWatchesParams{LimitCount: 10}
			watches := []forkdb.ChatWakeupWatch{testutil.Fake(t, faker, forkdb.ChatWakeupWatch{})}
			fdb.EXPECT().ListReadyChatWakeupWatches(gomock.Any(), arg).Return(watches, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionRead).Returns(watches)
		},
		"MarkChatWakeupWatchDelivered": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			wakeup := testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})
			arg := testutil.Fake(t, faker, forkdb.MarkChatWakeupWatchDeliveredParams{WakeupID: wakeup.ID})
			watch := testutil.Fake(t, faker, forkdb.ChatWakeupWatch{WakeupID: wakeup.ID, ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatWakeupByID(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
			fdb.EXPECT().MarkChatWakeupWatchDelivered(gomock.Any(), arg).Return(watch, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(watch)
		},
		"MarkChatWakeupWatchFailed": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			wakeup := testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})
			arg := testutil.Fake(t, faker, forkdb.MarkChatWakeupWatchFailedParams{WakeupID: wakeup.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatWakeupByID(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
			fdb.EXPECT().MarkChatWakeupWatchFailed(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"ClaimDuePullRequestWatches": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.ClaimDuePullRequestWatchesParams{})
			rows := []forkdb.ClaimDuePullRequestWatchesRow{testutil.Fake(t, faker, forkdb.ClaimDuePullRequestWatchesRow{})}
			fdb.EXPECT().ClaimDuePullRequestWatches(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionUpdate).Returns(rows)
		},
		"ClaimChatProcessWatchRechecks": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.ClaimChatProcessWatchRechecksParams{})
			watches := []forkdb.ChatWakeupWatch{testutil.Fake(t, faker, forkdb.ChatWakeupWatch{})}
			fdb.EXPECT().ClaimChatProcessWatchRechecks(gomock.Any(), arg).Return(watches, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionUpdate).Returns(watches)
		},
		"FireChatProcessWatches": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.FireChatProcessWatchesParams{})
			chats := []uuid.UUID{uuid.New()}
			fdb.EXPECT().FireChatProcessWatches(gomock.Any(), arg).Return(chats, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionUpdate).Returns(chats)
		},
		"ChatProcessWatchTakesLines": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.ChatProcessWatchTakesLinesParams{})
			fdb.EXPECT().ChatProcessWatchTakesLines(gomock.Any(), arg).Return(true, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionRead).Returns(true)
		},
		"MarkChatProcessWatchesReported": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.MarkChatProcessWatchesReportedParams{})
			fdb.EXPECT().MarkChatProcessWatchesReported(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionUpdate).Returns(int64(1))
		},
		"MarkLostChatProcessWatches": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.MarkLostChatProcessWatchesParams{})
			chats := []uuid.UUID{uuid.New()}
			fdb.EXPECT().MarkLostChatProcessWatches(gomock.Any(), arg).Return(chats, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionUpdate).Returns(chats)
		},
		"RecordPullRequestWatchPoll": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			wakeup := testutil.Fake(t, faker, forkdb.ChatWakeup{ChatID: chat.ID})
			arg := testutil.Fake(t, faker, forkdb.RecordPullRequestWatchPollParams{WakeupID: wakeup.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatWakeupByID(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
			fdb.EXPECT().RecordPullRequestWatchPoll(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(1))
		},
		"SumChatWakeupRunCountsSince": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.SumChatWakeupRunCountsSinceParams{})
			row := forkdb.SumChatWakeupRunCountsSinceRow{ChatRuns: 4, OrganizationRuns: 9}
			fdb.EXPECT().SumChatWakeupRunCountsSince(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionRead).Returns(row)
		},
		"SumChatCostMicrosSince": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.SumChatCostMicrosSinceParams{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().SumChatCostMicrosSince(gomock.Any(), arg).Return(int64(1500), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(int64(1500))
		},
		"SumOrganizationWakeupChatCostMicrosSince": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.SumOrganizationWakeupChatCostMicrosSinceParams{})
			fdb.EXPECT().SumOrganizationWakeupChatCostMicrosSince(gomock.Any(), arg).Return(int64(2500), nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat, policy.ActionRead).Returns(int64(2500))
		},
		"CountChatUserNotificationsSince": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.CountChatUserNotificationsSinceParams{})
			fdb.EXPECT().CountChatUserNotificationsSince(gomock.Any(), arg).Return(int64(3), nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceNotificationMessage, policy.ActionRead).Returns(int64(3))
		},
		"InsertChatUserNotification": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.InsertChatUserNotificationParams{})
			fdb.EXPECT().InsertChatUserNotification(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceNotificationMessage, policy.ActionCreate).Returns()
		},
		"GetChatUserNotificationByToolCallID": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			row := testutil.Fake(t, faker, forkdb.ChatUserNotification{})
			fdb.EXPECT().GetChatUserNotificationByToolCallID(gomock.Any(), row.ToolCallID.UUID).Return(row, nil).AnyTimes()
			check.Args(row.ToolCallID.UUID).Asserts(rbac.ResourceNotificationMessage, policy.ActionRead).Returns(row)
		},
		"InsertChatUserNotificationForToolCall": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.InsertChatUserNotificationForToolCallParams{})
			fdb.EXPECT().InsertChatUserNotificationForToolCall(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceNotificationMessage, policy.ActionCreate).Returns(int64(1))
		},
		"MarkChatUserNotificationSent": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.MarkChatUserNotificationSentParams{})
			fdb.EXPECT().MarkChatUserNotificationSent(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceNotificationMessage, policy.ActionUpdate).Returns()
		},
		"DeleteOldChatUserNotifications": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			fdb.EXPECT().DeleteOldChatUserNotifications(gomock.Any(), int32(1000)).Return(int64(2), nil).AnyTimes()
			check.Args(int32(1000)).Asserts(rbac.ResourceSystem, policy.ActionDelete).Returns(int64(2))
		},
		"UpsertChatAPNsDevice": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.UpsertChatAPNsDeviceParams{})
			arg.MaxDevices = 1
			fdb.EXPECT().UpsertChatAPNsDevice(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceWebpushSubscription.WithOwner(arg.UserID.String()), policy.ActionCreate).Returns()
		},
		"GetChatAPNsDevice": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			device := testutil.Fake(t, faker, forkdb.ChatApnsDevice{})
			arg := forkdb.GetChatAPNsDeviceParams{UserID: device.UserID, DeviceToken: device.DeviceToken}
			fdb.EXPECT().GetChatAPNsDevice(gomock.Any(), arg).Return(device, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceWebpushSubscription.WithOwner(device.UserID.String()), policy.ActionRead).Returns(device)
		},
		"GetChatAPNsDevicesByUserID": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			device := testutil.Fake(t, faker, forkdb.ChatApnsDevice{})
			fdb.EXPECT().GetChatAPNsDevicesByUserID(gomock.Any(), device.UserID).Return([]forkdb.ChatApnsDevice{device}, nil).AnyTimes()
			check.Args(device.UserID).Asserts(rbac.ResourceWebpushSubscription.WithOwner(device.UserID.String()), policy.ActionRead).Returns([]forkdb.ChatApnsDevice{device})
		},
		"DeleteChatAPNsDevice": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.DeleteChatAPNsDeviceParams{})
			fdb.EXPECT().DeleteChatAPNsDevice(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceWebpushSubscription.WithOwner(arg.UserID.String()), policy.ActionDelete).Returns()
		},
		"DeleteChatAPNsDeviceByToken": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.DeleteChatAPNsDeviceByTokenParams{})
			fdb.EXPECT().DeleteChatAPNsDeviceByToken(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceWebpushSubscription, policy.ActionDelete).Returns()
		},
		"UpdateChatAPNsDeviceEnvironment": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := testutil.Fake(t, faker, forkdb.UpdateChatAPNsDeviceEnvironmentParams{})
			fdb.EXPECT().UpdateChatAPNsDeviceEnvironment(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceWebpushSubscription, policy.ActionCreate).Returns()
		},
		"GetChatUserModelPreferences": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			u := testutil.Fake(t, faker, database.User{})
			org := testutil.Fake(t, faker, database.Organization{})
			arg := forkdb.GetChatUserModelPreferencesParams{UserID: u.ID, OrganizationID: org.ID}
			rows := []forkdb.ChatUserModelPreference{testutil.Fake(t, faker, forkdb.ChatUserModelPreference{UserID: u.ID, OrganizationID: org.ID})}
			db.EXPECT().GetUserByID(gomock.Any(), u.ID).Return(u, nil).AnyTimes()
			fdb.EXPECT().GetChatUserModelPreferences(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(u, policy.ActionReadPersonal, org, policy.ActionRead).Returns(rows)
		},
		"UpsertChatUserModelPreference": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			u := testutil.Fake(t, faker, database.User{})
			org := testutil.Fake(t, faker, database.Organization{})
			arg := testutil.Fake(t, faker, forkdb.UpsertChatUserModelPreferenceParams{UserID: u.ID, OrganizationID: org.ID})
			row := forkdb.ChatUserModelPreference(arg)
			db.EXPECT().GetUserByID(gomock.Any(), u.ID).Return(u, nil).AnyTimes()
			fdb.EXPECT().UpsertChatUserModelPreference(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(u, policy.ActionUpdatePersonal, org, policy.ActionRead).Returns(row)
		},
		"DeleteChatUserModelPreference": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			u := testutil.Fake(t, faker, database.User{})
			org := testutil.Fake(t, faker, database.Organization{})
			arg := forkdb.DeleteChatUserModelPreferenceParams{OrganizationID: org.ID, UserID: u.ID, ModelConfigID: uuid.New()}
			db.EXPECT().GetUserByID(gomock.Any(), u.ID).Return(u, nil).AnyTimes()
			fdb.EXPECT().DeleteChatUserModelPreference(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(u, policy.ActionUpdatePersonal, org, policy.ActionRead).Returns()
		},
		"GetUserChatWorkspaceReuseSkipConfirmation": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			u := testutil.Fake(t, faker, database.User{})
			db.EXPECT().GetUserByID(gomock.Any(), u.ID).Return(u, nil).AnyTimes()
			fdb.EXPECT().GetUserChatWorkspaceReuseSkipConfirmation(gomock.Any(), u.ID).Return(true, nil).AnyTimes()
			check.Args(u.ID).Asserts(u, policy.ActionReadPersonal).Returns(true)
		},
		"UpsertUserChatWorkspaceReuseSkipConfirmation": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			u := testutil.Fake(t, faker, database.User{})
			arg := forkdb.UpsertUserChatWorkspaceReuseSkipConfirmationParams{UserID: u.ID, SkipConfirmation: true}
			db.EXPECT().GetUserByID(gomock.Any(), u.ID).Return(u, nil).AnyTimes()
			fdb.EXPECT().UpsertUserChatWorkspaceReuseSkipConfirmation(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(u, policy.ActionUpdatePersonal).Returns()
		},
		"InsertSandboxOperation": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			ws := testutil.Fake(t, faker, database.Workspace{})
			build := testutil.Fake(t, faker, database.WorkspaceBuild{WorkspaceID: ws.ID})
			op := testutil.Fake(t, faker, forkdb.SandboxOperation{WorkspaceID: ws.ID, WorkspaceBuildID: build.ID})
			arg := forkdb.InsertSandboxOperationParams{ID: op.ID, WorkspaceBuildID: build.ID}
			db.EXPECT().GetWorkspaceBuildByID(gomock.Any(), build.ID).Return(build, nil).AnyTimes()
			db.EXPECT().GetWorkspaceByID(gomock.Any(), ws.ID).Return(ws, nil).AnyTimes()
			fdb.EXPECT().InsertSandboxOperation(gomock.Any(), arg).Return(op, nil).AnyTimes()
			check.Args(arg).Asserts(ws, policy.ActionUpdate).Returns(op)
		},
		"GetSandboxOperation": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			ws := testutil.Fake(t, faker, database.Workspace{})
			op := testutil.Fake(t, faker, forkdb.SandboxOperation{WorkspaceID: ws.ID})
			fdb.EXPECT().GetSandboxOperation(gomock.Any(), op.ID).Return(op, nil).AnyTimes()
			db.EXPECT().GetWorkspaceByID(gomock.Any(), ws.ID).Return(ws, nil).AnyTimes()
			check.Args(op.ID).Asserts(ws, policy.ActionRead).Returns(op)
		},
		"SupersedeSandboxOperations": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			ws := testutil.Fake(t, faker, database.Workspace{})
			op := testutil.Fake(t, faker, forkdb.SandboxOperation{WorkspaceID: ws.ID})
			arg := forkdb.SupersedeSandboxOperationsParams{WorkspaceID: ws.ID, Generation: 2}
			db.EXPECT().GetWorkspaceByID(gomock.Any(), ws.ID).Return(ws, nil).AnyTimes()
			fdb.EXPECT().SupersedeSandboxOperations(gomock.Any(), arg).Return([]forkdb.SandboxOperation{op}, nil).AnyTimes()
			check.Args(arg).Asserts(ws, policy.ActionUpdate).Returns([]forkdb.SandboxOperation{op})
		},
		"ClaimSandboxOperation": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			ws := testutil.Fake(t, faker, database.Workspace{})
			op := testutil.Fake(t, faker, forkdb.SandboxOperation{WorkspaceID: ws.ID})
			arg := forkdb.ClaimSandboxOperationParams{ID: op.ID, WorkspaceID: ws.ID}
			db.EXPECT().GetWorkspaceByID(gomock.Any(), ws.ID).Return(ws, nil).AnyTimes()
			fdb.EXPECT().ClaimSandboxOperation(gomock.Any(), arg).Return(op, nil).AnyTimes()
			check.Args(arg).Asserts(ws, policy.ActionUpdate).Returns(op)
		},
		"CompleteSandboxOperation": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			ws := testutil.Fake(t, faker, database.Workspace{})
			op := testutil.Fake(t, faker, forkdb.SandboxOperation{WorkspaceID: ws.ID})
			arg := forkdb.CompleteSandboxOperationParams{ID: op.ID, WorkspaceID: ws.ID, Status: forkdb.SandboxOperationStatusDone}
			db.EXPECT().GetWorkspaceByID(gomock.Any(), ws.ID).Return(ws, nil).AnyTimes()
			fdb.EXPECT().CompleteSandboxOperation(gomock.Any(), arg).Return(op, nil).AnyTimes()
			check.Args(arg).Asserts(ws, policy.ActionUpdate).Returns(op)
		},
		"GetLiveOlderSandboxLease": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			ws := testutil.Fake(t, faker, database.Workspace{})
			op := forkdb.GetLiveOlderSandboxLeaseRow{Generation: 1, RemainingMs: 1000}
			arg := forkdb.GetLiveOlderSandboxLeaseParams{WorkspaceID: ws.ID, Generation: 2}
			db.EXPECT().GetWorkspaceByID(gomock.Any(), ws.ID).Return(ws, nil).AnyTimes()
			fdb.EXPECT().GetLiveOlderSandboxLease(gomock.Any(), arg).Return(op, nil).AnyTimes()
			check.Args(arg).Asserts(ws, policy.ActionRead).Returns(op)
		},
		"RenewSandboxOperationLease": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			ws := testutil.Fake(t, faker, database.Workspace{})
			op := testutil.Fake(t, faker, forkdb.SandboxOperation{WorkspaceID: ws.ID})
			arg := forkdb.RenewSandboxOperationLeaseParams{ID: op.ID, WorkspaceID: ws.ID, LeaseSeconds: 60}
			db.EXPECT().GetWorkspaceByID(gomock.Any(), ws.ID).Return(ws, nil).AnyTimes()
			fdb.EXPECT().RenewSandboxOperationLease(gomock.Any(), arg).Return(op, nil).AnyTimes()
			check.Args(arg).Asserts(ws, policy.ActionUpdate).Returns(op)
		},
		"ReleaseSandboxOperationLease": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			ws := testutil.Fake(t, faker, database.Workspace{})
			arg := forkdb.ReleaseSandboxOperationLeaseParams{ID: uuid.New(), WorkspaceID: ws.ID}
			db.EXPECT().GetWorkspaceByID(gomock.Any(), ws.ID).Return(ws, nil).AnyTimes()
			fdb.EXPECT().ReleaseSandboxOperationLease(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(ws, policy.ActionUpdate).Returns()
		},
		"InsertPluginPack": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			pack := testutil.Fake(t, faker, forkdb.PluginPack{})
			arg := forkdb.InsertPluginPackParams{ID: pack.ID, OrganizationID: pack.OrganizationID, Name: pack.Name}
			fdb.EXPECT().InsertPluginPack(gomock.Any(), arg).Return(pack, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceOrganizationSkill.InOrg(pack.OrganizationID), policy.ActionCreate).Returns(pack)
		},
		"GetPluginPackByID": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			pack := testutil.Fake(t, faker, forkdb.PluginPack{})
			fdb.EXPECT().GetPluginPackByID(gomock.Any(), pack.ID).Return(pack, nil).AnyTimes()
			check.Args(pack.ID).Asserts(pluginPackObject(pack), policy.ActionRead).Returns(pack)
		},
		"GetPluginPacksByOrganizationID": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			pack := testutil.Fake(t, faker, forkdb.PluginPack{})
			fdb.EXPECT().GetPluginPacksByOrganizationID(gomock.Any(), pack.OrganizationID).Return([]forkdb.PluginPack{pack}, nil).AnyTimes()
			check.Args(pack.OrganizationID).
				Asserts(rbac.ResourceOrganizationSkill.InOrg(pack.OrganizationID), policy.ActionRead).
				Returns([]forkdb.PluginPack{pack})
		},
		"InsertPluginPackProject": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			project := testutil.Fake(t, faker, database.ChatProject{})
			arg := forkdb.InsertPluginPackProjectParams{ProjectID: project.ID, PackID: uuid.New()}
			row := forkdb.PluginPackProject{ProjectID: project.ID, PackID: arg.PackID}
			db.EXPECT().GetChatProjectByID(gomock.Any(), project.ID).Return(project, nil).AnyTimes()
			fdb.EXPECT().InsertPluginPackProject(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(project, policy.ActionUpdate).Returns(row)
		},
		"DeletePluginPackProject": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			project := testutil.Fake(t, faker, database.ChatProject{})
			arg := forkdb.DeletePluginPackProjectParams{ProjectID: project.ID, PackID: uuid.New()}
			db.EXPECT().GetChatProjectByID(gomock.Any(), project.ID).Return(project, nil).AnyTimes()
			fdb.EXPECT().DeletePluginPackProject(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(project, policy.ActionUpdate).Returns()
		},
		"GetPluginPacksByProjectID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			project := testutil.Fake(t, faker, database.ChatProject{})
			rows := []forkdb.GetPluginPacksByProjectIDRow{testutil.Fake(t, faker, forkdb.GetPluginPacksByProjectIDRow{})}
			db.EXPECT().GetChatProjectByID(gomock.Any(), project.ID).Return(project, nil).AnyTimes()
			fdb.EXPECT().GetPluginPacksByProjectID(gomock.Any(), project.ID).Return(rows, nil).AnyTimes()
			check.Args(project.ID).Asserts(project, policy.ActionRead).Returns(rows)
		},
		"GetChatPinnedSkillsByChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			rows := []forkdb.ChatPinnedSkill{{ChatID: chat.ID, SkillSource: "personal", SkillName: "deploy"}}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatPinnedSkillsByChatID(gomock.Any(), chat.ID).Return(rows, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(rows)
		},
		"DeleteChatPinnedSkills": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteChatPinnedSkills(gomock.Any(), chat.ID).Return(nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"InsertChatFamilyMessage": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.InsertChatFamilyMessageParams{ID: uuid.New(), OrganizationID: chat.OrganizationID, SenderChatID: uuid.New(), RecipientChatID: chat.ID, CreatedAt: dbtime.Now()}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertChatFamilyMessage(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"GetChatFileInfo": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			info := testutil.Fake(t, faker, forkdb.GetChatFileInfoRow{})
			fdb.EXPECT().GetChatFileInfo(gomock.Any(), info.ID).Return(info, nil).AnyTimes()
			db.EXPECT().GetAuthorizedChatsByChatFileID(gomock.Any(), info.ID, gomock.Any()).Return([]database.Chat{}, nil).AnyTimes()
			check.Args(info.ID).Asserts(info, policy.ActionRead).Returns(info)
		},
		"GetChatFilePiece": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			info := testutil.Fake(t, faker, forkdb.GetChatFileInfoRow{})
			arg := forkdb.GetChatFilePieceParams{ID: info.ID, StartAt: 1, Length: 3}
			fdb.EXPECT().GetChatFileInfo(gomock.Any(), info.ID).Return(info, nil).AnyTimes()
			fdb.EXPECT().GetChatFilePiece(gomock.Any(), arg).Return([]byte("abc"), nil).AnyTimes()
			db.EXPECT().GetAuthorizedChatsByChatFileID(gomock.Any(), info.ID, gomock.Any()).Return([]database.Chat{}, nil).AnyTimes()
			check.Args(arg).Asserts(info, policy.ActionRead).Returns([]byte("abc"))
		},
		"InsertChatFileIfAbsent": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := forkdb.InsertChatFileIfAbsentParams{ID: uuid.New(), OwnerID: uuid.New(), OrganizationID: uuid.New(), Name: "out.png", Mimetype: "image/png", Data: []byte("png")}
			fdb.EXPECT().InsertChatFileIfAbsent(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceChat.WithOwner(arg.OwnerID.String()).InOrg(arg.OrganizationID), policy.ActionCreate).Returns(int64(1))
		},
		"CountChatFamilyMessagesSince": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.CountChatFamilyMessagesSinceParams{OrganizationID: chat.OrganizationID, SenderChatID: chat.ID, Since: dbtime.Now()}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().CountChatFamilyMessagesSince(gomock.Any(), arg).Return(int64(2), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(int64(2))
		},
		"GetChatReportMessages": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.GetChatReportMessagesParams{ChatID: chat.ID, LimitCount: 1}
			rows := []forkdb.GetChatReportMessagesRow{{ID: 7, ContentVersion: 1}}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatReportMessages(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(rows)
		},
		"DeleteChatFamilyMessagesBefore": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.DeleteChatFamilyMessagesBeforeParams{OrganizationID: chat.OrganizationID, SenderChatID: chat.ID, Before: dbtime.Now()}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteChatFamilyMessagesBefore(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"GetChatFamilyMessageRecipient": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			recipient := uuid.New()
			arg := forkdb.GetChatFamilyMessageRecipientParams{ID: uuid.New(), OrganizationID: chat.OrganizationID, SenderChatID: chat.ID}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatFamilyMessageRecipient(gomock.Any(), arg).Return(recipient, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(recipient)
		},
		"InsertChatSubagentMessage": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.InsertChatSubagentMessageParams{ID: uuid.New(), OrganizationID: chat.OrganizationID, SenderChatID: uuid.New(), RecipientChatID: chat.ID, CreatedAt: dbtime.Now()}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertChatSubagentMessage(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"DeleteChatSubagentMessagesBefore": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.DeleteChatSubagentMessagesBeforeParams{OrganizationID: chat.OrganizationID, SenderChatID: chat.ID, Before: dbtime.Now()}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteChatSubagentMessagesBefore(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"GetChatSubagentMessageRecipient": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			recipient := uuid.New()
			arg := forkdb.GetChatSubagentMessageRecipientParams{ID: uuid.New(), OrganizationID: chat.OrganizationID, SenderChatID: chat.ID}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetChatSubagentMessageRecipient(gomock.Any(), arg).Return(recipient, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(recipient)
		},
		"ListChatFamilyMembers": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.ListChatFamilyMembersParams{RootID: chat.ID, LimitCount: 101}
			rows := []forkdb.ListChatFamilyMembersRow{{ID: chat.ID, Title: chat.Title, Status: chat.Status}}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().ListChatFamilyMembers(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns(rows)
		},
		"InsertChatPinnedSkills": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.InsertChatPinnedSkillsParams{ChatID: chat.ID, SkillSources: []string{"personal"}, SkillNames: []string{"deploy"}}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertChatPinnedSkills(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"InsertChatExcludedPluginPack": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.InsertChatExcludedPluginPackParams{ChatID: chat.ID, PackID: uuid.New()}
			row := forkdb.ChatExcludedPluginPack{ChatID: chat.ID, PackID: arg.PackID}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertChatExcludedPluginPack(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(row)
		},
		"DeleteChatExcludedPluginPack": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.DeleteChatExcludedPluginPackParams{ChatID: chat.ID, PackID: uuid.New()}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteChatExcludedPluginPack(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"GetExcludedPluginPacksByChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			rows := []forkdb.GetExcludedPluginPacksByChatIDRow{testutil.Fake(t, faker, forkdb.GetExcludedPluginPacksByChatIDRow{})}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetExcludedPluginPacksByChatID(gomock.Any(), chat.ID).Return(rows, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(rows)
		},
		"InsertChatPluginPack": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.InsertChatPluginPackParams{ChatID: chat.ID, PackID: uuid.New()}
			row := forkdb.ChatPluginPack{ChatID: chat.ID, PackID: arg.PackID}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertChatPluginPack(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(row)
		},
		"DeleteChatPluginPack": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := forkdb.DeleteChatPluginPackParams{ChatID: chat.ID, PackID: uuid.New()}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().DeleteChatPluginPack(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"GetPluginPacksByChatID": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			rows := []forkdb.GetPluginPacksByChatIDRow{testutil.Fake(t, faker, forkdb.GetPluginPacksByChatIDRow{})}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetPluginPacksByChatID(gomock.Any(), chat.ID).Return(rows, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(rows)
		},
		"UpdatePluginPackCommit": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			pack := testutil.Fake(t, faker, forkdb.PluginPack{})
			arg := forkdb.UpdatePluginPackCommitParams{ID: pack.ID, Ref: "v2", CommitSha: pack.CommitSha}
			fdb.EXPECT().GetPluginPackByID(gomock.Any(), pack.ID).Return(pack, nil).AnyTimes()
			fdb.EXPECT().UpdatePluginPackCommit(gomock.Any(), arg).Return(pack, nil).AnyTimes()
			check.Args(arg).Asserts(pluginPackObject(pack), policy.ActionUpdate).Returns(pack)
		},
		"DeletePluginPackByID": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			pack := testutil.Fake(t, faker, forkdb.PluginPack{})
			fdb.EXPECT().GetPluginPackByID(gomock.Any(), pack.ID).Return(pack, nil).AnyTimes()
			fdb.EXPECT().DeletePluginPackByID(gomock.Any(), pack.ID).Return(nil).AnyTimes()
			check.Args(pack.ID).Asserts(pluginPackObject(pack), policy.ActionDelete).Returns()
		},
		"InsertPluginPackResources": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			pack := testutil.Fake(t, faker, forkdb.PluginPack{})
			arg := forkdb.InsertPluginPackResourcesParams{PackID: pack.ID, Paths: []string{"SKILL.md"}, Contents: [][]byte{[]byte("x")}, ContentHashes: []string{"h"}}
			fdb.EXPECT().GetPluginPackByID(gomock.Any(), pack.ID).Return(pack, nil).AnyTimes()
			fdb.EXPECT().InsertPluginPackResources(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(pluginPackObject(pack), policy.ActionUpdate).Returns()
		},
		"DeletePluginPackResources": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			pack := testutil.Fake(t, faker, forkdb.PluginPack{})
			fdb.EXPECT().GetPluginPackByID(gomock.Any(), pack.ID).Return(pack, nil).AnyTimes()
			fdb.EXPECT().DeletePluginPackResources(gomock.Any(), pack.ID).Return(nil).AnyTimes()
			check.Args(pack.ID).Asserts(pluginPackObject(pack), policy.ActionUpdate).Returns()
		},
		"GetPluginPackCommitPaths": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			pack := testutil.Fake(t, faker, forkdb.PluginPack{})
			rows := []forkdb.GetPluginPackCommitPathsRow{{CommitSha: pack.CommitSha, Path: sql.NullString{String: "SKILL.md", Valid: true}}}
			fdb.EXPECT().GetPluginPackByID(gomock.Any(), pack.ID).Return(pack, nil).AnyTimes()
			fdb.EXPECT().GetPluginPackCommitPaths(gomock.Any(), pack.ID).Return(rows, nil).AnyTimes()
			check.Args(pack.ID).Asserts(pluginPackObject(pack), policy.ActionRead).Returns(rows)
		},
		"GetPluginPackResources": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			pack := testutil.Fake(t, faker, forkdb.PluginPack{})
			resources := []forkdb.PluginPackResource{{PackID: pack.ID, Path: "SKILL.md", Content: []byte("x"), ContentHash: "h"}}
			fdb.EXPECT().GetPluginPackByID(gomock.Any(), pack.ID).Return(pack, nil).AnyTimes()
			fdb.EXPECT().GetPluginPackResources(gomock.Any(), pack.ID).Return(resources, nil).AnyTimes()
			check.Args(pack.ID).Asserts(pluginPackObject(pack), policy.ActionRead).Returns(resources)
		},
		"GetPluginPackSources": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			row := testutil.Fake(t, faker, forkdb.PluginPackSource{})
			fdb.EXPECT().GetPluginPackSources(gomock.Any(), row.OrganizationID).Return(row, nil).AnyTimes()
			check.Args(row.OrganizationID).Asserts(rbac.ResourceOrganizationSkill.InOrg(row.OrganizationID), policy.ActionRead).Returns(row)
		},
		"UpsertPluginPackSources": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			row := testutil.Fake(t, faker, forkdb.PluginPackSource{})
			arg := forkdb.UpsertPluginPackSourcesParams{OrganizationID: row.OrganizationID, Hosts: []string{"github.com"}}
			fdb.EXPECT().UpsertPluginPackSources(gomock.Any(), arg).Return(row, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceOrganizationSkill.InOrg(row.OrganizationID), policy.ActionUpdate).Returns(row)
		},
		"InsertPlugin": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			plugin := testutil.Fake(t, faker, forkdb.Plugin{})
			arg := forkdb.InsertPluginParams{ID: plugin.ID, OrganizationID: plugin.OrganizationID, Name: plugin.Name}
			fdb.EXPECT().InsertPlugin(gomock.Any(), arg).Return(plugin, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourcePlugin.InOrg(plugin.OrganizationID), policy.ActionCreate).Returns(plugin)
		},
		"GetPluginByID": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			plugin := testutil.Fake(t, faker, forkdb.Plugin{})
			fdb.EXPECT().GetPluginByID(gomock.Any(), plugin.ID).Return(plugin, nil).AnyTimes()
			check.Args(plugin.ID).Asserts(plugin, policy.ActionRead).Returns(plugin)
		},
		"GetPluginsByOrganizationID": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			plugin := testutil.Fake(t, faker, forkdb.Plugin{})
			fdb.EXPECT().GetPluginsByOrganizationID(gomock.Any(), plugin.OrganizationID).Return([]forkdb.Plugin{plugin}, nil).AnyTimes()
			check.Args(plugin.OrganizationID).
				Asserts(rbac.ResourcePlugin.InOrg(plugin.OrganizationID), policy.ActionRead).
				Returns([]forkdb.Plugin{plugin})
		},
		"UpdatePluginConfig": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			plugin := testutil.Fake(t, faker, forkdb.Plugin{})
			arg := forkdb.UpdatePluginConfigParams{ID: plugin.ID, Config: `{"k":"v"}`}
			fdb.EXPECT().GetPluginByID(gomock.Any(), plugin.ID).Return(plugin, nil).AnyTimes()
			fdb.EXPECT().UpdatePluginConfig(gomock.Any(), arg).Return(plugin, nil).AnyTimes()
			check.Args(arg).Asserts(plugin, policy.ActionUpdate).Returns(plugin)
		},
		"UpdatePluginEnabled": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			plugin := testutil.Fake(t, faker, forkdb.Plugin{})
			arg := forkdb.UpdatePluginEnabledParams{ID: plugin.ID, Enabled: false}
			fdb.EXPECT().GetPluginByID(gomock.Any(), plugin.ID).Return(plugin, nil).AnyTimes()
			fdb.EXPECT().UpdatePluginEnabled(gomock.Any(), arg).Return(plugin, nil).AnyTimes()
			check.Args(arg).Asserts(plugin, policy.ActionUpdate).Returns(plugin)
		},
		"DeletePluginByID": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			plugin := testutil.Fake(t, faker, forkdb.Plugin{})
			fdb.EXPECT().GetPluginByID(gomock.Any(), plugin.ID).Return(plugin, nil).AnyTimes()
			fdb.EXPECT().DeletePluginByID(gomock.Any(), plugin.ID).Return(nil).AnyTimes()
			check.Args(plugin.ID).Asserts(plugin, policy.ActionDelete).Returns()
		},
		"UpdatePluginLastError": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			arg := forkdb.UpdatePluginLastErrorParams{ID: uuid.New(), LastError: "boom"}
			fdb.EXPECT().UpdatePluginLastError(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionUpdate).Returns()
		},
		"AcquirePluginLeases": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			plugin := testutil.Fake(t, faker, forkdb.Plugin{})
			arg := forkdb.AcquirePluginLeasesParams{RunnerID: uuid.New(), LeaseSeconds: 30, MaxPlugins: 10}
			fdb.EXPECT().AcquirePluginLeases(gomock.Any(), arg).Return([]forkdb.Plugin{plugin}, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionUpdate).Returns([]forkdb.Plugin{plugin})
		},
		"RenewPluginLeases": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			arg := forkdb.RenewPluginLeasesParams{RunnerID: uuid.New(), LeaseSeconds: 30}
			rows := []forkdb.RenewPluginLeasesRow{{ID: uuid.New(), UpdatedAt: dbtime.Now()}}
			fdb.EXPECT().RenewPluginLeases(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionUpdate).Returns(rows)
		},
		"ReleasePluginLeases": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			runnerID := uuid.New()
			fdb.EXPECT().ReleasePluginLeases(gomock.Any(), runnerID).Return(nil).AnyTimes()
			check.Args(runnerID).Asserts(rbac.ResourceSystem, policy.ActionUpdate).Returns()
		},
		"InsertPluginLinkCode": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			arg := forkdb.InsertPluginLinkCodeParams{CodeHash: []byte("hash"), PluginID: uuid.New(), UserID: uuid.New(), ExpiresAt: dbtime.Now()}
			fdb.EXPECT().InsertPluginLinkCode(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionCreate).Returns()
		},
		"ConsumePluginLinkCode": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			code := testutil.Fake(t, faker, forkdb.PluginLinkCode{})
			arg := forkdb.ConsumePluginLinkCodeParams{PluginID: code.PluginID, CodeHash: code.CodeHash}
			fdb.EXPECT().ConsumePluginLinkCode(gomock.Any(), arg).Return(code, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionDelete).Returns(code)
		},
		"DeletePluginLinkCodesByUser": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			arg := forkdb.DeletePluginLinkCodesByUserParams{PluginID: uuid.New(), UserID: uuid.New()}
			fdb.EXPECT().DeletePluginLinkCodesByUser(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionDelete).Returns()
		},
		"UpsertPluginUserLink": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			link := testutil.Fake(t, faker, forkdb.PluginUserLink{})
			arg := forkdb.UpsertPluginUserLinkParams{PluginID: link.PluginID, ExternalID: link.ExternalID, UserID: link.UserID}
			fdb.EXPECT().UpsertPluginUserLink(gomock.Any(), arg).Return(link, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionUpdate).Returns(link)
		},
		"GetPluginUserLink": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			link := testutil.Fake(t, faker, forkdb.PluginUserLink{})
			arg := forkdb.GetPluginUserLinkParams{PluginID: link.PluginID, ExternalID: link.ExternalID}
			fdb.EXPECT().GetPluginUserLink(gomock.Any(), arg).Return(link, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionRead).Returns(link)
		},
		"GetPluginUserLinksByPluginID": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			link := testutil.Fake(t, faker, forkdb.PluginUserLink{})
			fdb.EXPECT().GetPluginUserLinksByPluginID(gomock.Any(), link.PluginID).Return([]forkdb.PluginUserLink{link}, nil).AnyTimes()
			check.Args(link.PluginID).Asserts(rbac.ResourceSystem, policy.ActionRead).Returns([]forkdb.PluginUserLink{link})
		},
		"GetLinkablePluginsByUserID": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			row := testutil.Fake(t, faker, forkdb.GetLinkablePluginsByUserIDRow{})
			userID := uuid.New()
			fdb.EXPECT().GetLinkablePluginsByUserID(gomock.Any(), userID).Return([]forkdb.GetLinkablePluginsByUserIDRow{row}, nil).AnyTimes()
			check.Args(userID).Asserts(rbac.ResourceSystem, policy.ActionRead).Returns([]forkdb.GetLinkablePluginsByUserIDRow{row})
		},
		"GetPluginUserLinksByUserID": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			link := testutil.Fake(t, faker, forkdb.PluginUserLink{})
			fdb.EXPECT().GetPluginUserLinksByUserID(gomock.Any(), link.UserID).Return([]forkdb.PluginUserLink{link}, nil).AnyTimes()
			check.Args(link.UserID).Asserts(rbac.ResourceSystem, policy.ActionRead).Returns([]forkdb.PluginUserLink{link})
		},
		"GetPluginUserLinksByPluginAndUser": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			link := testutil.Fake(t, faker, forkdb.PluginUserLink{})
			arg := forkdb.GetPluginUserLinksByPluginAndUserParams{PluginID: link.PluginID, UserID: link.UserID}
			fdb.EXPECT().GetPluginUserLinksByPluginAndUser(gomock.Any(), arg).Return([]forkdb.PluginUserLink{link}, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionRead).Returns([]forkdb.PluginUserLink{link})
		},
		"DeletePluginUserLink": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			arg := forkdb.DeletePluginUserLinkParams{PluginID: uuid.New(), ExternalID: "+15550100"}
			fdb.EXPECT().DeletePluginUserLink(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionDelete).Returns()
		},
		"SetPluginUserLinkActiveChat": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			arg := forkdb.SetPluginUserLinkActiveChatParams{PluginID: uuid.New(), ExternalID: "+15550100", ActiveChatID: uuid.NullUUID{UUID: uuid.New(), Valid: true}}
			fdb.EXPECT().SetPluginUserLinkActiveChat(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionUpdate).Returns()
		},
		"EnsurePluginChatBinding": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			arg := forkdb.EnsurePluginChatBindingParams{PluginID: uuid.New(), ChatID: uuid.New()}
			fdb.EXPECT().EnsurePluginChatBinding(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionCreate).Returns()
		},
		"GetPluginLeaseSummary": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			runnerID := uuid.New()
			row := forkdb.GetPluginLeaseSummaryRow{Enabled: 2, Acquirable: 1}
			fdb.EXPECT().GetPluginLeaseSummary(gomock.Any(), runnerID).Return(row, nil).AnyTimes()
			check.Args(runnerID).Asserts(rbac.ResourceSystem, policy.ActionRead).Returns(row)
		},
		"EnsurePluginChatBindings": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			pluginID := uuid.New()
			fdb.EXPECT().EnsurePluginChatBindings(gomock.Any(), pluginID).Return(nil).AnyTimes()
			check.Args(pluginID).Asserts(rbac.ResourceSystem, policy.ActionCreate).Returns()
		},
		"GetPluginChatBindingsDue": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			row := testutil.Fake(t, faker, forkdb.GetPluginChatBindingsDueRow{})
			arg := forkdb.GetPluginChatBindingsDueParams{PluginID: row.PluginID, LimitCount: 10}
			fdb.EXPECT().GetPluginChatBindingsDue(gomock.Any(), arg).Return([]forkdb.GetPluginChatBindingsDueRow{row}, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionRead).Returns([]forkdb.GetPluginChatBindingsDueRow{row})
		},
		"UpdatePluginChatBindingDelivered": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			arg := forkdb.UpdatePluginChatBindingDeliveredParams{
				PluginID:      uuid.New(),
				ChatID:        uuid.New(),
				SentMessageID: 42,
				SentStatus:    database.NullChatStatus{ChatStatus: database.ChatStatusWaiting, Valid: true},
			}
			fdb.EXPECT().UpdatePluginChatBindingDelivered(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionUpdate).Returns()
		},
		"UpdatePluginChatBindingFailed": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			arg := forkdb.UpdatePluginChatBindingFailedParams{PluginID: uuid.New(), ChatID: uuid.New(), NextAttemptAt: dbtime.Now()}
			fdb.EXPECT().UpdatePluginChatBindingFailed(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionUpdate).Returns()
		},
		"InsertUserAgentDefinition": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			def := userAgentDefinition(uuid.New(), uuid.New(), "reviewer")
			arg := forkdb.InsertUserAgentDefinitionParams{OrganizationID: def.OrganizationID, UserID: def.UserID.UUID, Name: def.Name, Content: def.Content}
			fdb.EXPECT().InsertUserAgentDefinition(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(
				rbac.ResourceOrganization.WithID(def.OrganizationID).InOrg(def.OrganizationID), policy.ActionRead,
				rbac.ResourceUserSkill.WithOwner(def.UserID.UUID.String()), policy.ActionCreate,
			).Returns(def)
		},
		"GetUserAgentDefinitionByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			def := userAgentDefinition(uuid.New(), uuid.New(), "reviewer")
			arg := forkdb.GetUserAgentDefinitionByNameParams{OrganizationID: def.OrganizationID, UserID: def.UserID.UUID, Name: def.Name}
			fdb.EXPECT().GetUserAgentDefinitionByName(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(
				rbac.ResourceOrganization.WithID(def.OrganizationID).InOrg(def.OrganizationID), policy.ActionRead,
				rbac.ResourceUserSkill.WithOwner(def.UserID.UUID.String()), policy.ActionRead,
			).Returns(def)
		},
		"ListUserAgentDefinitionMetadata": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			arg := forkdb.ListUserAgentDefinitionMetadataParams{OrganizationID: uuid.New(), UserID: uuid.New()}
			rows := []forkdb.ListUserAgentDefinitionMetadataRow{testutil.Fake(t, faker, forkdb.ListUserAgentDefinitionMetadataRow{
				OrganizationID: arg.OrganizationID,
				UserID:         uuid.NullUUID{UUID: arg.UserID, Valid: true},
			})}
			fdb.EXPECT().ListUserAgentDefinitionMetadata(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(
				rbac.ResourceOrganization.WithID(arg.OrganizationID).InOrg(arg.OrganizationID), policy.ActionRead,
				rbac.ResourceUserSkill.WithOwner(arg.UserID.String()), policy.ActionRead,
			).Returns(rows)
		},
		"UpdateUserAgentDefinitionByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			def := userAgentDefinition(uuid.New(), uuid.New(), "reviewer")
			arg := forkdb.UpdateUserAgentDefinitionByNameParams{OrganizationID: def.OrganizationID, UserID: def.UserID.UUID, Name: def.Name, Enabled: sql.NullBool{Bool: false, Valid: true}}
			fdb.EXPECT().UpdateUserAgentDefinitionByName(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(
				rbac.ResourceOrganization.WithID(def.OrganizationID).InOrg(def.OrganizationID), policy.ActionRead,
				rbac.ResourceUserSkill.WithOwner(def.UserID.UUID.String()), policy.ActionUpdate,
			).Returns(def)
		},
		"DeleteUserAgentDefinitionByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			def := userAgentDefinition(uuid.New(), uuid.New(), "reviewer")
			arg := forkdb.DeleteUserAgentDefinitionByNameParams{OrganizationID: def.OrganizationID, UserID: def.UserID.UUID, Name: def.Name}
			fdb.EXPECT().DeleteUserAgentDefinitionByName(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(
				rbac.ResourceOrganization.WithID(def.OrganizationID).InOrg(def.OrganizationID), policy.ActionRead,
				rbac.ResourceUserSkill.WithOwner(def.UserID.UUID.String()), policy.ActionDelete,
			).Returns(def)
		},
		"InsertOrganizationAgentDefinition": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			def := organizationAgentDefinition(uuid.New(), "reviewer")
			arg := forkdb.InsertOrganizationAgentDefinitionParams{OrganizationID: def.OrganizationID, Name: def.Name, Content: def.Content, GroupAcl: def.GroupAcl, UserAcl: def.UserAcl}
			fdb.EXPECT().InsertOrganizationAgentDefinition(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceOrganizationSkill.InOrg(def.OrganizationID), policy.ActionCreate).Returns(def)
		},
		"GetOrganizationAgentDefinitionByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			def := organizationAgentDefinition(uuid.New(), "reviewer")
			arg := forkdb.GetOrganizationAgentDefinitionByNameParams{OrganizationID: def.OrganizationID, Name: def.Name}
			fdb.EXPECT().GetOrganizationAgentDefinitionByName(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(organizationAgentDefinitionObject(def), policy.ActionRead).Returns(def)
		},
		"GetOrganizationAgentDefinitionByNameForUpdate": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			def := organizationAgentDefinition(uuid.New(), "reviewer")
			arg := forkdb.GetOrganizationAgentDefinitionByNameForUpdateParams{OrganizationID: def.OrganizationID, Name: def.Name}
			fdb.EXPECT().GetOrganizationAgentDefinitionByNameForUpdate(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(organizationAgentDefinitionObject(def), policy.ActionRead).Returns(def)
		},
		"UpdateOrganizationAgentDefinitionACLByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			def := organizationAgentDefinition(uuid.New(), "reviewer")
			arg := forkdb.UpdateOrganizationAgentDefinitionACLByNameParams{OrganizationID: def.OrganizationID, Name: def.Name, GroupAcl: database.ChatACL{}, UserAcl: def.UserAcl}
			fdb.EXPECT().GetOrganizationAgentDefinitionByName(gomock.Any(), forkdb.GetOrganizationAgentDefinitionByNameParams{OrganizationID: def.OrganizationID, Name: def.Name}).Return(def, nil).AnyTimes()
			fdb.EXPECT().UpdateOrganizationAgentDefinitionACLByName(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(organizationAgentDefinitionObject(def), policy.ActionShare).Returns(def)
		},
		// The NotAuthorized subtest gets no rows back: the post-filter drops
		// every row that the actor cannot read.
		"ListOrganizationAgentDefinitionMetadata": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			def := organizationAgentDefinition(uuid.New(), "reviewer")
			row := forkdb.ListOrganizationAgentDefinitionMetadataRow{ID: def.ID, OrganizationID: def.OrganizationID, Name: def.Name, GroupAcl: def.GroupAcl, UserAcl: def.UserAcl}
			fdb.EXPECT().ListOrganizationAgentDefinitionMetadata(gomock.Any(), def.OrganizationID).Return([]forkdb.ListOrganizationAgentDefinitionMetadataRow{row}, nil).AnyTimes()
			check.Args(def.OrganizationID).Asserts(organizationAgentDefinitionObject(def), policy.ActionRead).Returns([]forkdb.ListOrganizationAgentDefinitionMetadataRow{row})
		},
		"UpdateOrganizationAgentDefinitionByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			def := organizationAgentDefinition(uuid.New(), "reviewer")
			arg := forkdb.UpdateOrganizationAgentDefinitionByNameParams{OrganizationID: def.OrganizationID, Name: def.Name, Enabled: sql.NullBool{Bool: false, Valid: true}}
			fdb.EXPECT().GetOrganizationAgentDefinitionByName(gomock.Any(), forkdb.GetOrganizationAgentDefinitionByNameParams{OrganizationID: def.OrganizationID, Name: def.Name}).Return(def, nil).AnyTimes()
			fdb.EXPECT().UpdateOrganizationAgentDefinitionByName(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(organizationAgentDefinitionObject(def), policy.ActionUpdate).Returns(def)
		},
		"DeleteOrganizationAgentDefinitionByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			def := organizationAgentDefinition(uuid.New(), "reviewer")
			arg := forkdb.DeleteOrganizationAgentDefinitionByNameParams{OrganizationID: def.OrganizationID, Name: def.Name}
			fdb.EXPECT().GetOrganizationAgentDefinitionByName(gomock.Any(), forkdb.GetOrganizationAgentDefinitionByNameParams(arg)).Return(def, nil).AnyTimes()
			fdb.EXPECT().DeleteOrganizationAgentDefinitionByName(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(organizationAgentDefinitionObject(def), policy.ActionDelete).Returns(def)
		},
		"InsertProjectAgentDefinition": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			project := testutil.Fake(t, faker, database.ChatProject{})
			arg := forkdb.InsertProjectAgentDefinitionParams{OrganizationID: project.OrganizationID, ProjectID: project.ID, Name: "reviewer"}
			def := projectAgentDefinition(project, arg.Name)
			db.EXPECT().GetChatProjectByID(gomock.Any(), project.ID).Return(project, nil).AnyTimes()
			fdb.EXPECT().InsertProjectAgentDefinition(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(project, policy.ActionUpdate).Returns(def)
		},
		"GetProjectAgentDefinitionByName": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			project := testutil.Fake(t, faker, database.ChatProject{})
			arg := forkdb.GetProjectAgentDefinitionByNameParams{ProjectID: project.ID, Name: "reviewer"}
			def := projectAgentDefinition(project, arg.Name)
			db.EXPECT().GetChatProjectByID(gomock.Any(), project.ID).Return(project, nil).AnyTimes()
			fdb.EXPECT().GetProjectAgentDefinitionByName(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(project, policy.ActionRead).Returns(def)
		},
		"ListProjectAgentDefinitionMetadata": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			project := testutil.Fake(t, faker, database.ChatProject{})
			rows := []forkdb.ListProjectAgentDefinitionMetadataRow{
				testutil.Fake(t, faker, forkdb.ListProjectAgentDefinitionMetadataRow{ProjectID: uuid.NullUUID{UUID: project.ID, Valid: true}}),
			}
			db.EXPECT().GetChatProjectByID(gomock.Any(), project.ID).Return(project, nil).AnyTimes()
			fdb.EXPECT().ListProjectAgentDefinitionMetadata(gomock.Any(), project.ID).Return(rows, nil).AnyTimes()
			check.Args(project.ID).Asserts(project, policy.ActionRead).Returns(rows)
		},
		"UpdateProjectAgentDefinitionByName": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			project := testutil.Fake(t, faker, database.ChatProject{})
			arg := forkdb.UpdateProjectAgentDefinitionByNameParams{ProjectID: project.ID, Name: "reviewer"}
			def := projectAgentDefinition(project, arg.Name)
			db.EXPECT().GetChatProjectByID(gomock.Any(), project.ID).Return(project, nil).AnyTimes()
			fdb.EXPECT().UpdateProjectAgentDefinitionByName(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(project, policy.ActionUpdate).Returns(def)
		},
		"DeleteProjectAgentDefinitionByName": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			project := testutil.Fake(t, faker, database.ChatProject{})
			arg := forkdb.DeleteProjectAgentDefinitionByNameParams{ProjectID: project.ID, Name: "reviewer"}
			def := projectAgentDefinition(project, arg.Name)
			db.EXPECT().GetChatProjectByID(gomock.Any(), project.ID).Return(project, nil).AnyTimes()
			fdb.EXPECT().DeleteProjectAgentDefinitionByName(gomock.Any(), arg).Return(def, nil).AnyTimes()
			check.Args(arg).Asserts(project, policy.ActionUpdate).Returns(def)
		},
		"InsertUserSavedWorkflow": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			wf := userSavedWorkflow(uuid.New(), uuid.New(), "triage")
			arg := forkdb.InsertUserSavedWorkflowParams{OrganizationID: wf.OrganizationID, UserID: wf.UserID.UUID, Name: wf.Name, Script: wf.Script}
			fdb.EXPECT().InsertUserSavedWorkflow(gomock.Any(), arg).Return(wf, nil).AnyTimes()
			check.Args(arg).Asserts(
				rbac.ResourceOrganization.WithID(wf.OrganizationID).InOrg(wf.OrganizationID), policy.ActionRead,
				rbac.ResourceUserSkill.WithOwner(wf.UserID.UUID.String()), policy.ActionCreate,
			).Returns(wf)
		},
		"GetUserSavedWorkflowByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			wf := userSavedWorkflow(uuid.New(), uuid.New(), "triage")
			arg := forkdb.GetUserSavedWorkflowByNameParams{OrganizationID: wf.OrganizationID, UserID: wf.UserID.UUID, Name: wf.Name}
			fdb.EXPECT().GetUserSavedWorkflowByName(gomock.Any(), arg).Return(wf, nil).AnyTimes()
			check.Args(arg).Asserts(
				rbac.ResourceOrganization.WithID(wf.OrganizationID).InOrg(wf.OrganizationID), policy.ActionRead,
				rbac.ResourceUserSkill.WithOwner(wf.UserID.UUID.String()), policy.ActionRead,
			).Returns(wf)
		},
		"ListUserSavedWorkflowMetadata": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			wf := userSavedWorkflow(uuid.New(), uuid.New(), "triage")
			arg := forkdb.ListUserSavedWorkflowMetadataParams{OrganizationID: wf.OrganizationID, UserID: wf.UserID.UUID}
			rows := []forkdb.ListUserSavedWorkflowMetadataRow{{ID: wf.ID, OrganizationID: wf.OrganizationID, UserID: wf.UserID, Name: wf.Name}}
			fdb.EXPECT().ListUserSavedWorkflowMetadata(gomock.Any(), arg).Return(rows, nil).AnyTimes()
			check.Args(arg).Asserts(
				rbac.ResourceOrganization.WithID(arg.OrganizationID).InOrg(arg.OrganizationID), policy.ActionRead,
				rbac.ResourceUserSkill.WithOwner(arg.UserID.String()), policy.ActionRead,
			).Returns(rows)
		},
		"UpdateUserSavedWorkflowByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			wf := userSavedWorkflow(uuid.New(), uuid.New(), "triage")
			arg := forkdb.UpdateUserSavedWorkflowByNameParams{OrganizationID: wf.OrganizationID, UserID: wf.UserID.UUID, Name: wf.Name, Script: sql.NullString{String: wf.Script, Valid: true}}
			fdb.EXPECT().UpdateUserSavedWorkflowByName(gomock.Any(), arg).Return(wf, nil).AnyTimes()
			check.Args(arg).Asserts(
				rbac.ResourceOrganization.WithID(wf.OrganizationID).InOrg(wf.OrganizationID), policy.ActionRead,
				rbac.ResourceUserSkill.WithOwner(wf.UserID.UUID.String()), policy.ActionUpdate,
			).Returns(wf)
		},
		"DeleteUserSavedWorkflowByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			wf := userSavedWorkflow(uuid.New(), uuid.New(), "triage")
			arg := forkdb.DeleteUserSavedWorkflowByNameParams{OrganizationID: wf.OrganizationID, UserID: wf.UserID.UUID, Name: wf.Name}
			fdb.EXPECT().DeleteUserSavedWorkflowByName(gomock.Any(), arg).Return(wf, nil).AnyTimes()
			check.Args(arg).Asserts(
				rbac.ResourceOrganization.WithID(wf.OrganizationID).InOrg(wf.OrganizationID), policy.ActionRead,
				rbac.ResourceUserSkill.WithOwner(wf.UserID.UUID.String()), policy.ActionDelete,
			).Returns(wf)
		},
		"ShareUserSavedWorkflowByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			wf := organizationSavedWorkflow(uuid.New(), "triage")
			owner := uuid.New()
			arg := forkdb.ShareUserSavedWorkflowByNameParams{OrganizationID: wf.OrganizationID, UserID: owner, Name: wf.Name}
			fdb.EXPECT().ShareUserSavedWorkflowByName(gomock.Any(), arg).Return(wf, nil).AnyTimes()
			check.Args(arg).Asserts(
				rbac.ResourceOrganization.WithID(wf.OrganizationID).InOrg(wf.OrganizationID), policy.ActionRead,
				rbac.ResourceUserSkill.WithOwner(owner.String()), policy.ActionDelete,
				rbac.ResourceOrganization.WithID(wf.OrganizationID).InOrg(wf.OrganizationID), policy.ActionRead,
				rbac.ResourceUserSkill.WithOwner(owner.String()), policy.ActionRead,
			).Returns(wf)
		},
		"InsertOrganizationSavedWorkflow": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			wf := organizationSavedWorkflow(uuid.New(), "triage")
			arg := forkdb.InsertOrganizationSavedWorkflowParams{OrganizationID: wf.OrganizationID, CreatedBy: uuid.New(), Name: wf.Name, Script: wf.Script, GroupAcl: wf.GroupAcl, UserAcl: wf.UserAcl}
			fdb.EXPECT().InsertOrganizationSavedWorkflow(gomock.Any(), arg).Return(wf, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceOrganizationSkill.InOrg(wf.OrganizationID), policy.ActionCreate).Returns(wf)
		},
		"GetOrganizationSavedWorkflowByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			wf := organizationSavedWorkflow(uuid.New(), "triage")
			arg := forkdb.GetOrganizationSavedWorkflowByNameParams{OrganizationID: wf.OrganizationID, Name: wf.Name}
			fdb.EXPECT().GetOrganizationSavedWorkflowByName(gomock.Any(), arg).Return(wf, nil).AnyTimes()
			check.Args(arg).Asserts(organizationSavedWorkflowObject(wf), policy.ActionRead).Returns(wf)
		},
		"GetOrganizationSavedWorkflowByNameForUpdate": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			wf := organizationSavedWorkflow(uuid.New(), "triage")
			arg := forkdb.GetOrganizationSavedWorkflowByNameForUpdateParams{OrganizationID: wf.OrganizationID, Name: wf.Name}
			fdb.EXPECT().GetOrganizationSavedWorkflowByNameForUpdate(gomock.Any(), arg).Return(wf, nil).AnyTimes()
			check.Args(arg).Asserts(organizationSavedWorkflowObject(wf), policy.ActionRead).Returns(wf)
		},
		// The NotAuthorized subtest gets no rows back: the post-filter drops
		// every row that the actor cannot read.
		"ListOrganizationSavedWorkflowMetadata": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			wf := organizationSavedWorkflow(uuid.New(), "triage")
			row := forkdb.ListOrganizationSavedWorkflowMetadataRow{ID: wf.ID, OrganizationID: wf.OrganizationID, Name: wf.Name, GroupAcl: wf.GroupAcl, UserAcl: wf.UserAcl}
			fdb.EXPECT().ListOrganizationSavedWorkflowMetadata(gomock.Any(), wf.OrganizationID).Return([]forkdb.ListOrganizationSavedWorkflowMetadataRow{row}, nil).AnyTimes()
			check.Args(wf.OrganizationID).Asserts(organizationSavedWorkflowObject(wf), policy.ActionRead).Returns([]forkdb.ListOrganizationSavedWorkflowMetadataRow{row})
		},
		"UpdateOrganizationSavedWorkflowByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			wf := organizationSavedWorkflow(uuid.New(), "triage")
			arg := forkdb.UpdateOrganizationSavedWorkflowByNameParams{OrganizationID: wf.OrganizationID, Name: wf.Name, Script: sql.NullString{String: wf.Script, Valid: true}}
			fdb.EXPECT().GetOrganizationSavedWorkflowByName(gomock.Any(), forkdb.GetOrganizationSavedWorkflowByNameParams{OrganizationID: wf.OrganizationID, Name: wf.Name}).Return(wf, nil).AnyTimes()
			fdb.EXPECT().UpdateOrganizationSavedWorkflowByName(gomock.Any(), arg).Return(wf, nil).AnyTimes()
			check.Args(arg).Asserts(organizationSavedWorkflowObject(wf), policy.ActionUpdate).Returns(wf)
		},
		"UpdateOrganizationSavedWorkflowACLByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			wf := organizationSavedWorkflow(uuid.New(), "triage")
			arg := forkdb.UpdateOrganizationSavedWorkflowACLByNameParams{OrganizationID: wf.OrganizationID, Name: wf.Name, GroupAcl: database.ChatACL{}, UserAcl: wf.UserAcl}
			fdb.EXPECT().GetOrganizationSavedWorkflowByName(gomock.Any(), forkdb.GetOrganizationSavedWorkflowByNameParams{OrganizationID: wf.OrganizationID, Name: wf.Name}).Return(wf, nil).AnyTimes()
			fdb.EXPECT().UpdateOrganizationSavedWorkflowACLByName(gomock.Any(), arg).Return(wf, nil).AnyTimes()
			check.Args(arg).Asserts(organizationSavedWorkflowObject(wf), policy.ActionShare).Returns(wf)
		},
		"DeleteOrganizationSavedWorkflowByName": func(_ *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			wf := organizationSavedWorkflow(uuid.New(), "triage")
			arg := forkdb.DeleteOrganizationSavedWorkflowByNameParams{OrganizationID: wf.OrganizationID, Name: wf.Name}
			fdb.EXPECT().GetOrganizationSavedWorkflowByName(gomock.Any(), forkdb.GetOrganizationSavedWorkflowByNameParams{OrganizationID: wf.OrganizationID, Name: wf.Name}).Return(wf, nil).AnyTimes()
			fdb.EXPECT().DeleteOrganizationSavedWorkflowByName(gomock.Any(), arg).Return(wf, nil).AnyTimes()
			check.Args(arg).Asserts(organizationSavedWorkflowObject(wf), policy.ActionDelete).Returns(wf)
		},
		// Workflow journal queries authorize through the chat that owns the
		// run, fetched by ID on the fork store.
		"GetWorkflowRun": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.WorkflowRun{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRun(gomock.Any(), run.ID).Return(run, nil).AnyTimes()
			check.Args(run.ID).Asserts(chat, policy.ActionRead).Returns(run)
		},
		"GetWorkflowStepsByRun": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.WorkflowRun{ChatID: chat.ID})
			steps := []forkdb.WorkflowStep{testutil.Fake(t, faker, forkdb.WorkflowStep{RunID: run.ID})}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRun(gomock.Any(), run.ID).Return(run, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowStepsByRun(gomock.Any(), run.ID).Return(steps, nil).AnyTimes()
			check.Args(run.ID).Asserts(chat, policy.ActionRead).Returns(steps)
		},
		"GetWorkflowStep": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.WorkflowRun{ChatID: chat.ID})
			step := testutil.Fake(t, faker, forkdb.WorkflowStep{RunID: run.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowStep(gomock.Any(), step.ID).Return(step, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRun(gomock.Any(), run.ID).Return(run, nil).AnyTimes()
			check.Args(step.ID).Asserts(chat, policy.ActionRead).Returns(step)
		},
		"InsertWorkflowRun": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			arg := testutil.Fake(t, faker, forkdb.InsertWorkflowRunParams{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().InsertWorkflowRun(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"InsertWorkflowStep": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.WorkflowRun{ChatID: chat.ID})
			arg := testutil.Fake(t, faker, forkdb.InsertWorkflowStepParams{RunID: run.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRun(gomock.Any(), run.ID).Return(run, nil).AnyTimes()
			fdb.EXPECT().InsertWorkflowStep(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(1))
		},
		"MarkStaleWorkflowRunsInterrupted": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			arg := forkdb.MarkStaleWorkflowRunsInterruptedParams{
				ErrText:     "the coderd process restarted before the run ended",
				StaleBefore: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			}
			fdb.EXPECT().MarkStaleWorkflowRunsInterrupted(gomock.Any(), arg).Return(int64(2), nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionUpdate).Returns(int64(2))
		},
		"HeartbeatWorkflowRuns": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			ids := []uuid.UUID{uuid.New()}
			arg := forkdb.HeartbeatWorkflowRunsParams{
				Now:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				Ids:     ids,
				OwnerID: uuid.NullUUID{UUID: uuid.New(), Valid: true},
			}
			fdb.EXPECT().HeartbeatWorkflowRuns(gomock.Any(), arg).Return(ids, nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionUpdate).Returns(ids)
		},
		"ReleaseWorkflowRuns": func(t *testing.T, _ *dbmock.MockStore, fdb *forkdbmock.MockStore, _ *gofakeit.Faker, check *expects) {
			arg := forkdb.ReleaseWorkflowRunsParams{
				ErrText: "the coderd process restarted before the run ended",
				OwnerID: uuid.NullUUID{UUID: uuid.New(), Valid: true},
			}
			fdb.EXPECT().ReleaseWorkflowRuns(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(rbac.ResourceSystem, policy.ActionUpdate).Returns(int64(1))
		},
		"ClaimWorkflowRun": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.WorkflowRun{ChatID: chat.ID})
			arg := testutil.Fake(t, faker, forkdb.ClaimWorkflowRunParams{ID: run.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRun(gomock.Any(), run.ID).Return(run, nil).AnyTimes()
			fdb.EXPECT().ClaimWorkflowRun(gomock.Any(), arg).Return(run, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(run)
		},
		"UpdateWorkflowRunPhases": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.WorkflowRun{ChatID: chat.ID})
			arg := testutil.Fake(t, faker, forkdb.UpdateWorkflowRunPhasesParams{ID: run.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRun(gomock.Any(), run.ID).Return(run, nil).AnyTimes()
			fdb.EXPECT().UpdateWorkflowRunPhases(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"UpdateWorkflowRunStatus": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.WorkflowRun{ChatID: chat.ID})
			arg := testutil.Fake(t, faker, forkdb.UpdateWorkflowRunStatusParams{ID: run.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRun(gomock.Any(), run.ID).Return(run, nil).AnyTimes()
			fdb.EXPECT().UpdateWorkflowRunStatus(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(1))
		},
		"MarkWorkflowStepReused": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.WorkflowRun{ChatID: chat.ID})
			step := testutil.Fake(t, faker, forkdb.WorkflowStep{RunID: run.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowStep(gomock.Any(), step.ID).Return(step, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRun(gomock.Any(), run.ID).Return(run, nil).AnyTimes()
			fdb.EXPECT().MarkWorkflowStepReused(gomock.Any(), step.ID).Return(nil).AnyTimes()
			check.Args(step.ID).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"MarkWorkflowStepsReusedByRun": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.WorkflowRun{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRun(gomock.Any(), run.ID).Return(run, nil).AnyTimes()
			fdb.EXPECT().MarkWorkflowStepsReusedByRun(gomock.Any(), run.ID).Return(nil).AnyTimes()
			check.Args(run.ID).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"SetWorkflowRunLogs": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.WorkflowRun{ChatID: chat.ID})
			arg := testutil.Fake(t, faker, forkdb.SetWorkflowRunLogsParams{ID: run.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRun(gomock.Any(), run.ID).Return(run, nil).AnyTimes()
			fdb.EXPECT().SetWorkflowRunLogs(gomock.Any(), arg).Return(nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns()
		},
		"UpdateWorkflowStep": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.WorkflowRun{ChatID: chat.ID})
			step := testutil.Fake(t, faker, forkdb.WorkflowStep{RunID: run.ID})
			arg := testutil.Fake(t, faker, forkdb.UpdateWorkflowStepParams{ID: step.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowStep(gomock.Any(), step.ID).Return(step, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRun(gomock.Any(), run.ID).Return(run, nil).AnyTimes()
			fdb.EXPECT().UpdateWorkflowStep(gomock.Any(), arg).Return(int64(1), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(1))
		},
		"GetWorkflowRunsByChat": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.GetWorkflowRunsByChatRow{ChatID: chat.ID})
			arg := testutil.Fake(t, faker, forkdb.GetWorkflowRunsByChatParams{ChatID: chat.ID})
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRunsByChat(gomock.Any(), arg).Return([]forkdb.GetWorkflowRunsByChatRow{run}, nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionRead).Returns([]forkdb.GetWorkflowRunsByChatRow{run})
		},
		"GetWorkflowRunStepCountsByChat": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.WorkflowRun{ChatID: chat.ID})
			counts := []forkdb.GetWorkflowRunStepCountsByChatRow{{RunID: run.ID, Status: "reported", StepCount: 1}}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRunStepCountsByChat(gomock.Any(), chat.ID).Return(counts, nil).AnyTimes()
			check.Args(chat.ID).Asserts(chat, policy.ActionRead).Returns(counts)
		},
		"FailOpenWorkflowStepsOfRun": func(t *testing.T, db *dbmock.MockStore, fdb *forkdbmock.MockStore, faker *gofakeit.Faker, check *expects) {
			chat := testutil.Fake(t, faker, database.Chat{})
			run := testutil.Fake(t, faker, forkdb.WorkflowRun{ChatID: chat.ID})
			arg := forkdb.FailOpenWorkflowStepsOfRunParams{RunID: run.ID, ErrText: "stopped by user"}
			db.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
			fdb.EXPECT().GetWorkflowRun(gomock.Any(), run.ID).Return(run, nil).AnyTimes()
			fdb.EXPECT().FailOpenWorkflowStepsOfRun(gomock.Any(), arg).Return(int64(2), nil).AnyTimes()
			check.Args(arg).Asserts(chat, policy.ActionUpdate).Returns(int64(2))
		},
	}

	// Every fork query needs a case, like MethodTestSuite's accounting of
	// upstream's queries.
	storeType := reflect.TypeOf((*forkdb.Store)(nil)).Elem()
	for i := range storeType.NumMethod() {
		name := storeType.Method(i).Name
		require.Contains(t, cases, name, "fork query %q has no authorization test", name)
	}
	for name := range cases {
		_, ok := storeType.MethodByName(name)
		require.True(t, ok, "test case %q is not a fork query", name)
	}

	for name, testCaseF := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			runForkMethodCase(t, name, testCaseF)
		})
	}
}

func runForkMethodCase(t *testing.T, methodName string, testCaseF forkMethodCase) {
	ctrl := gomock.NewController(t)
	fdb := forkdbmock.NewMockStore(ctrl)
	mDB := dbmock.NewMockStore(ctrl)
	mDB.EXPECT().Wrappers().Return([]string{}).AnyTimes()
	var testCase expects
	// Use a constant seed to prevent flakes from random data generation.
	testCaseF(t, mDB, fdb, gofakeit.New(0), &testCase)
	require.NotNil(t, testCase.assertions, "rbac assertions not set, use the 'check' parameter")

	fakeAuthorizer := &coderdtest.FakeAuthorizer{}
	rec := &coderdtest.RecordingAuthorizer{Wrapped: fakeAuthorizer}
	az := dbauthz.New(mDB, rec, slog.Make(), coderdtest.AccessControlStorePointer())
	wrapper, ok := az.(forkdb.Wrapper)
	require.True(t, ok, "dbauthz store does not wrap fork queries")
	fq := wrapper.ForkWrap(fdb)

	methodF := reflect.ValueOf(fq).MethodByName(methodName)
	callMethod := func(ctx context.Context) ([]reflect.Value, error) {
		resp := methodF.Call(append([]reflect.Value{reflect.ValueOf(ctx)}, testCase.inputs...))
		return splitResp(t, resp)
	}

	actor := rbac.Subject{
		ID:     testActorID.String(),
		Roles:  rbac.RoleIdentifiers{rbac.RoleOwner()},
		Groups: []string{},
		Scope:  rbac.ScopeAll,
	}
	ctx := dbauthz.As(context.Background(), actor)

	// The suite runs the NotAuthorized, Canceled and AsRemoveActor subtests
	// on t.
	s := &MethodTestSuite{}
	s.SetT(t)
	s.NotAuthorizedErrorTest(ctx, fakeAuthorizer, testCase, callMethod)
	s.NoActorErrorTest(callMethod)

	t.Run("Success", func(t *testing.T) {
		rec.Reset()
		fakeAuthorizer.AlwaysReturn(nil)

		outputs, err := callMethod(ctx)
		require.NoError(t, err, "method %q returned an error", methodName)
		if testCase.outputs != nil {
			require.Len(t, outputs, len(testCase.outputs), "method %q returned unexpected number of outputs", methodName)
			for i := range outputs {
				diff := cmp.Diff(testCase.outputs[i].Interface(), outputs[i].Interface(), cmpopts.EquateEmpty())
				require.Empty(t, diff, "method %q returned unexpected output %d (-want +got)", methodName, i)
			}
		}

		var pairs []rbactest.ActionObjectPair
		for _, assrt := range testCase.assertions {
			for _, action := range assrt.Actions {
				pairs = append(pairs, rbactest.ActionObjectPair{Action: action, Object: assrt.Object})
			}
		}
		rec.AssertActor(t, actor, pairs...)
		require.NoError(t, rec.AllAsserted(), "all rbac calls must be asserted")
	})
}

func userAgentDefinition(organizationID, userID uuid.UUID, name string) forkdb.AgentDefinition {
	def := organizationAgentDefinition(organizationID, name)
	def.UserID = uuid.NullUUID{UUID: userID, Valid: true}
	def.GroupAcl = database.ChatACL{}
	def.UserAcl = database.ChatACL{}
	return def
}

func organizationAgentDefinition(organizationID uuid.UUID, name string) forkdb.AgentDefinition {
	return forkdb.AgentDefinition{
		ID:             uuid.New(),
		OrganizationID: organizationID,
		Name:           name,
		Content:        "---\nname: " + name + "\n---\nReview the change.",
		Enabled:        true,
		GroupAcl:       database.ChatACL{uuid.NewString(): {Permissions: []policy.Action{policy.ActionRead}}},
		UserAcl:        database.ChatACL{uuid.NewString(): {Permissions: []policy.Action{policy.ActionRead, policy.ActionUpdate}}},
	}
}

func projectAgentDefinition(project database.ChatProject, name string) forkdb.AgentDefinition {
	return forkdb.AgentDefinition{
		ID:             uuid.New(),
		OrganizationID: project.OrganizationID,
		ProjectID:      uuid.NullUUID{UUID: project.ID, Valid: true},
		Name:           name,
		Content:        "---\nname: " + name + "\n---\nReview the change.",
		Enabled:        true,
	}
}

func organizationAgentDefinitionObject(def forkdb.AgentDefinition) rbac.Object {
	return rbac.ResourceOrganizationSkill.WithID(def.ID).InOrg(def.OrganizationID).
		WithGroupACL(def.GroupAcl.RBACACL()).
		WithACLUserList(def.UserAcl.RBACACL())
}

func userSavedWorkflow(organizationID, userID uuid.UUID, name string) forkdb.SavedWorkflow {
	wf := organizationSavedWorkflow(organizationID, name)
	wf.UserID = uuid.NullUUID{UUID: userID, Valid: true}
	wf.GroupAcl = database.ChatACL{}
	wf.UserAcl = database.ChatACL{}
	return wf
}

func organizationSavedWorkflow(organizationID uuid.UUID, name string) forkdb.SavedWorkflow {
	return forkdb.SavedWorkflow{
		ID:             uuid.New(),
		OrganizationID: organizationID,
		Name:           name,
		Script:         "def main(args):\n    return args\n",
		Phases:         []string{},
		GroupAcl:       database.ChatACL{uuid.NewString(): {Permissions: []policy.Action{policy.ActionRead}}},
		UserAcl:        database.ChatACL{uuid.NewString(): {Permissions: []policy.Action{policy.ActionRead, policy.ActionUpdate}}},
	}
}

func organizationSavedWorkflowObject(wf forkdb.SavedWorkflow) rbac.Object {
	return rbac.ResourceOrganizationSkill.WithID(wf.ID).InOrg(wf.OrganizationID).
		WithGroupACL(wf.GroupAcl.RBACACL()).
		WithACLUserList(wf.UserAcl.RBACACL())
}

// TestUserAgentDefinitionOrganizationMembership runs the user-tier queries
// against the real authorizer. Their RBAC object has no organization, so
// only the organization check of dbauthz keeps out users who are not members.
func TestUserAgentDefinitionOrganizationMembership(t *testing.T) {
	t.Parallel()

	setupCtx := testutil.Context(t, testutil.WaitLong)
	store, _ := dbtestutil.NewDB(t)
	db := dbauthz.New(store, rbac.NewAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, &slogtest.Options{
		IgnoreErrors: true,
	}), coderdtest.AccessControlStorePointer())
	fdb, err := forkdb.From(db)
	require.NoError(t, err)

	org := dbgen.Organization(t, store, database.Organization{})
	member := dbgen.User(t, store, database.User{})
	outsider := dbgen.User(t, store, database.User{})
	subject := func(userID uuid.UUID, roles ...rbac.RoleIdentifier) rbac.Subject {
		return rbac.Subject{
			ID:     userID.String(),
			Roles:  must(rolestore.Expand(setupCtx, store, roles)),
			Groups: []string{},
			Scope:  rbac.ExpandableScope(rbac.ScopeAll),
		}
	}
	memberSubject := subject(member.ID, rbac.RoleMember(), rbac.ScopedRoleOrgMember(org.ID))

	// The removed member created this row while they were a member.
	_, err = fdb.InsertUserAgentDefinition(dbauthz.As(setupCtx, memberSubject), forkdb.InsertUserAgentDefinitionParams{
		OrganizationID: org.ID,
		UserID:         member.ID,
		Name:           "removed-member",
		Content:        "Review the change.",
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name    string
		subject rbac.Subject
		allowed bool
	}{
		{name: "member", subject: memberSubject, allowed: true},
		{name: "non-member", subject: subject(outsider.ID, rbac.RoleMember()), allowed: false},
		{name: "removed-member", subject: subject(member.ID, rbac.RoleMember()), allowed: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := dbauthz.As(testutil.Context(t, testutil.WaitLong), tc.subject)
			userID := uuid.MustParse(tc.subject.ID)
			ops := []struct {
				name string
				run  func() error
			}{
				{"create", func() error {
					_, err := fdb.InsertUserAgentDefinition(ctx, forkdb.InsertUserAgentDefinitionParams{OrganizationID: org.ID, UserID: userID, Name: tc.name, Content: "Review the change."})
					return err
				}},
				{"read", func() error {
					_, err := fdb.GetUserAgentDefinitionByName(ctx, forkdb.GetUserAgentDefinitionByNameParams{OrganizationID: org.ID, UserID: userID, Name: tc.name})
					return err
				}},
				{"list", func() error {
					rows, err := fdb.ListUserAgentDefinitionMetadata(ctx, forkdb.ListUserAgentDefinitionMetadataParams{OrganizationID: org.ID, UserID: userID})
					if err == nil && !slices.ContainsFunc(rows, func(r forkdb.ListUserAgentDefinitionMetadataRow) bool { return r.Name == tc.name }) {
						return xerrors.Errorf("list misses %q", tc.name)
					}
					return err
				}},
				{"update", func() error {
					_, err := fdb.UpdateUserAgentDefinitionByName(ctx, forkdb.UpdateUserAgentDefinitionByNameParams{OrganizationID: org.ID, UserID: userID, Name: tc.name, Content: sql.NullString{String: "Review it again.", Valid: true}})
					return err
				}},
				{"delete", func() error {
					_, err := fdb.DeleteUserAgentDefinitionByName(ctx, forkdb.DeleteUserAgentDefinitionByNameParams{OrganizationID: org.ID, UserID: userID, Name: tc.name})
					return err
				}},
			}
			for _, op := range ops {
				err := op.run()
				if tc.allowed {
					require.NoError(t, err, op.name)
				} else {
					require.True(t, dbauthz.IsNotAuthorizedError(err), "%s: expected authorization failure, got: %v", op.name, err)
				}
			}
		})
	}
}

// TestOrganizationAgentDefinitionOrganizationMembership runs the
// organization-tier reads against the real authorizer: RBAC applies ACL
// grants only to organization members, so a direct grant stops working once
// its user leaves the organization.
func TestOrganizationAgentDefinitionOrganizationMembership(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	store, _ := dbtestutil.NewDB(t)
	db := dbauthz.New(store, rbac.NewAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, &slogtest.Options{
		IgnoreErrors: true,
	}), coderdtest.AccessControlStorePointer())
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	rawFDB, err := forkdb.From(store)
	require.NoError(t, err)

	org := dbgen.Organization(t, store, database.Organization{})
	grantee := dbgen.User(t, store, database.User{})
	_, err = rawFDB.InsertOrganizationAgentDefinition(ctx, forkdb.InsertOrganizationAgentDefinitionParams{
		OrganizationID: org.ID,
		Name:           "shared",
		Content:        "Review the change.",
		GroupAcl:       database.ChatACL{},
		UserAcl:        database.ChatACL{grantee.ID.String(): {Permissions: []policy.Action{policy.ActionRead}}},
	})
	require.NoError(t, err)
	subject := func(roles ...rbac.RoleIdentifier) rbac.Subject {
		return rbac.Subject{
			ID:     grantee.ID.String(),
			Roles:  must(rolestore.Expand(ctx, store, roles)),
			Groups: []string{},
			Scope:  rbac.ExpandableScope(rbac.ScopeAll),
		}
	}

	for _, tc := range []struct {
		name    string
		subject rbac.Subject
		allowed bool
	}{
		{name: "member", subject: subject(rbac.RoleMember(), rbac.ScopedRoleOrgMember(org.ID)), allowed: true},
		{name: "removed-member", subject: subject(rbac.RoleMember()), allowed: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := dbauthz.As(testutil.Context(t, testutil.WaitLong), tc.subject)
			_, getErr := fdb.GetOrganizationAgentDefinitionByName(ctx, forkdb.GetOrganizationAgentDefinitionByNameParams{OrganizationID: org.ID, Name: "shared"})
			rows, listErr := fdb.ListOrganizationAgentDefinitionMetadata(ctx, org.ID)
			if tc.allowed {
				require.NoError(t, getErr)
				require.NoError(t, listErr)
				require.Len(t, rows, 1)
				return
			}
			require.True(t, dbauthz.IsNotAuthorizedError(getErr), "get: %v", getErr)
			require.NoError(t, listErr)
			require.Empty(t, rows)
		})
	}
}

// TestSavedWorkflowRBAC runs the saved workflow queries against the real
// authorizer. A member manages their own user-tier workflows and cannot touch
// another member's. Organization-tier workflows are read through their ACL,
// and only an organization admin creates, edits, shares or deletes them.
func TestSavedWorkflowRBAC(t *testing.T) {
	t.Parallel()

	setupCtx := testutil.Context(t, testutil.WaitLong)
	store, _ := dbtestutil.NewDB(t)
	db := dbauthz.New(store, rbac.NewAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, &slogtest.Options{
		IgnoreErrors: true,
	}), coderdtest.AccessControlStorePointer())
	fdb, err := forkdb.From(db)
	require.NoError(t, err)

	org := dbgen.Organization(t, store, database.Organization{})
	subject := func(userID uuid.UUID, roles ...rbac.RoleIdentifier) rbac.Subject {
		return rbac.Subject{
			ID:     userID.String(),
			Roles:  must(rolestore.Expand(setupCtx, store, roles)),
			Groups: []string{org.ID.String()},
			Scope:  rbac.ExpandableScope(rbac.ScopeAll),
		}
	}
	adminUser := dbgen.User(t, store, database.User{})
	memberUser := dbgen.User(t, store, database.User{})
	otherUser := dbgen.User(t, store, database.User{})
	admin := dbauthz.As(setupCtx, subject(adminUser.ID, rbac.RoleMember(), rbac.ScopedRoleOrgMember(org.ID), rbac.ScopedRoleOrgAdmin(org.ID)))
	member := dbauthz.As(setupCtx, subject(memberUser.ID, rbac.RoleMember(), rbac.ScopedRoleOrgMember(org.ID)))
	other := dbauthz.As(setupCtx, subject(otherUser.ID, rbac.RoleMember(), rbac.ScopedRoleOrgMember(org.ID)))
	read := database.ChatACLEntry{Permissions: []policy.Action{policy.ActionRead}}

	// User tier: the owner has full access, another member has none.
	_, err = fdb.InsertUserSavedWorkflow(member, forkdb.InsertUserSavedWorkflowParams{OrganizationID: org.ID, UserID: memberUser.ID, CreatedBy: memberUser.ID, Name: "mine", Script: "def main(args):\n    return 1\n"})
	require.NoError(t, err)
	_, err = fdb.GetUserSavedWorkflowByName(member, forkdb.GetUserSavedWorkflowByNameParams{OrganizationID: org.ID, UserID: memberUser.ID, Name: "mine"})
	require.NoError(t, err)
	_, err = fdb.InsertUserSavedWorkflow(other, forkdb.InsertUserSavedWorkflowParams{OrganizationID: org.ID, UserID: memberUser.ID, Name: "planted", Script: ""})
	require.True(t, dbauthz.IsNotAuthorizedError(err), "create for another user: %v", err)
	_, err = fdb.GetUserSavedWorkflowByName(other, forkdb.GetUserSavedWorkflowByNameParams{OrganizationID: org.ID, UserID: memberUser.ID, Name: "mine"})
	require.True(t, dbauthz.IsNotAuthorizedError(err), "read another user's: %v", err)
	_, err = fdb.ListUserSavedWorkflowMetadata(other, forkdb.ListUserSavedWorkflowMetadataParams{OrganizationID: org.ID, UserID: memberUser.ID})
	require.True(t, dbauthz.IsNotAuthorizedError(err), "list another user's: %v", err)
	_, err = fdb.UpdateUserSavedWorkflowByName(other, forkdb.UpdateUserSavedWorkflowByNameParams{OrganizationID: org.ID, UserID: memberUser.ID, Name: "mine", Script: sql.NullString{String: "", Valid: true}})
	require.True(t, dbauthz.IsNotAuthorizedError(err), "edit another user's: %v", err)
	_, err = fdb.DeleteUserSavedWorkflowByName(other, forkdb.DeleteUserSavedWorkflowByNameParams{OrganizationID: org.ID, UserID: memberUser.ID, Name: "mine"})
	require.True(t, dbauthz.IsNotAuthorizedError(err), "delete another user's: %v", err)

	// Organization tier: a member cannot publish, the admin can.
	_, err = fdb.InsertOrganizationSavedWorkflow(member, forkdb.InsertOrganizationSavedWorkflowParams{OrganizationID: org.ID, CreatedBy: memberUser.ID, Name: "shared", Script: ""})
	require.True(t, dbauthz.IsNotAuthorizedError(err), "member publishes: %v", err)
	_, err = fdb.InsertOrganizationSavedWorkflow(admin, forkdb.InsertOrganizationSavedWorkflowParams{OrganizationID: org.ID, CreatedBy: adminUser.ID, Name: "shared", Script: "", GroupAcl: database.ChatACL{org.ID.String(): read}})
	require.NoError(t, err)
	_, err = fdb.InsertOrganizationSavedWorkflow(admin, forkdb.InsertOrganizationSavedWorkflowParams{OrganizationID: org.ID, CreatedBy: adminUser.ID, Name: "private", Script: ""})
	require.NoError(t, err)

	// The Everyone grant lets a member read and list, but not change, the shared row.
	_, err = fdb.GetOrganizationSavedWorkflowByName(member, forkdb.GetOrganizationSavedWorkflowByNameParams{OrganizationID: org.ID, Name: "shared"})
	require.NoError(t, err)
	_, err = fdb.GetOrganizationSavedWorkflowByName(member, forkdb.GetOrganizationSavedWorkflowByNameParams{OrganizationID: org.ID, Name: "private"})
	require.True(t, dbauthz.IsNotAuthorizedError(err), "read an unshared row: %v", err)
	rows, err := fdb.ListOrganizationSavedWorkflowMetadata(member, org.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1, "the list drops rows the member cannot read")
	require.Equal(t, "shared", rows[0].Name)
	_, err = fdb.UpdateOrganizationSavedWorkflowByName(member, forkdb.UpdateOrganizationSavedWorkflowByNameParams{OrganizationID: org.ID, Name: "shared", Script: sql.NullString{String: "", Valid: true}})
	require.True(t, dbauthz.IsNotAuthorizedError(err), "member edits: %v", err)
	_, err = fdb.UpdateOrganizationSavedWorkflowACLByName(member, forkdb.UpdateOrganizationSavedWorkflowACLByNameParams{OrganizationID: org.ID, Name: "private", UserAcl: database.ChatACL{memberUser.ID.String(): read}})
	require.True(t, dbauthz.IsNotAuthorizedError(err), "member shares: %v", err)
	_, err = fdb.DeleteOrganizationSavedWorkflowByName(member, forkdb.DeleteOrganizationSavedWorkflowByNameParams{OrganizationID: org.ID, Name: "shared"})
	require.True(t, dbauthz.IsNotAuthorizedError(err), "member deletes: %v", err)

	_, err = fdb.UpdateOrganizationSavedWorkflowByName(admin, forkdb.UpdateOrganizationSavedWorkflowByNameParams{OrganizationID: org.ID, Name: "shared", Description: sql.NullString{String: "Shared.", Valid: true}})
	require.NoError(t, err)
	_, err = fdb.UpdateOrganizationSavedWorkflowACLByName(admin, forkdb.UpdateOrganizationSavedWorkflowACLByNameParams{OrganizationID: org.ID, Name: "private", UserAcl: database.ChatACL{memberUser.ID.String(): read}})
	require.NoError(t, err)
	_, err = fdb.GetOrganizationSavedWorkflowByName(member, forkdb.GetOrganizationSavedWorkflowByNameParams{OrganizationID: org.ID, Name: "private"})
	require.NoError(t, err, "a direct grant")
	_, err = fdb.DeleteOrganizationSavedWorkflowByName(admin, forkdb.DeleteOrganizationSavedWorkflowByNameParams{OrganizationID: org.ID, Name: "shared"})
	require.NoError(t, err)
}

// TestChatClientPendingCallRBAC proves with real roles that the owner of a
// chat inserts, reads and deletes its pending client call, and that neither
// a user the chat is shared with read-only nor another member of the
// organization can do any of it. The args are private hook output, so read
// access to the chat does not reveal them.
func TestChatClientPendingCallRBAC(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	store, _ := dbtestutil.NewDB(t)
	db := dbauthz.New(store, rbac.NewAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, &slogtest.Options{
		IgnoreErrors: true,
	}), coderdtest.AccessControlStorePointer())
	fdb, err := forkdb.From(db)
	require.NoError(t, err)

	org := dbgen.Organization(t, store, database.Organization{})
	subject := func(userID uuid.UUID) rbac.Subject {
		roles := []rbac.RoleIdentifier{rbac.RoleMember(), rbac.ScopedRoleOrgMember(org.ID), rbac.ScopedRoleAgentsAccess(org.ID)}
		return rbac.Subject{
			ID:     userID.String(),
			Roles:  must(rolestore.Expand(ctx, store, roles)),
			Groups: []string{org.ID.String()},
			Scope:  rbac.ExpandableScope(rbac.ScopeAll),
		}
	}
	ownerUser := dbgen.User(t, store, database.User{})
	readerUser := dbgen.User(t, store, database.User{})
	otherUser := dbgen.User(t, store, database.User{})
	for _, u := range []database.User{ownerUser, readerUser, otherUser} {
		_ = dbgen.OrganizationMember(t, store, database.OrganizationMember{OrganizationID: org.ID, UserID: u.ID})
	}
	owner := dbauthz.As(ctx, subject(ownerUser.ID))
	reader := dbauthz.As(ctx, subject(readerUser.ID))
	other := dbauthz.As(ctx, subject(otherUser.ID))

	model := dbgen.ChatModelConfig(t, store, database.ChatModelConfig{OrganizationID: org.ID})
	chat := dbgen.Chat(t, store, database.Chat{OrganizationID: org.ID, OwnerID: ownerUser.ID, LastModelConfigID: model.ID})
	msg := dbgen.ChatMessage(t, store, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	err = store.UpdateChatACLByID(ctx, database.UpdateChatACLByIDParams{
		ID:       chat.ID,
		UserACL:  database.ChatACL{readerUser.ID.String(): database.ChatACLEntry{Permissions: []policy.Action{policy.ActionRead}}},
		GroupACL: database.ChatACL{},
	})
	require.NoError(t, err)
	_, err = db.GetChatByID(reader, chat.ID)
	require.NoError(t, err, "the reader can read the chat")
	_, err = db.GetChatByID(other, chat.ID)
	require.True(t, dbauthz.IsNotAuthorizedError(err), "the other member cannot read the chat: %v", err)

	insert := forkdb.InsertChatClientPendingCallParams{
		ChatID:              chat.ID,
		AssistantMessageID:  msg.ID,
		ProviderCallID:      "call_1",
		ToolName:            "coder_navigate",
		Args:                `{"path":"/"}`,
		OriginalInputDigest: make([]byte, 32),
		Now:                 dbtime.Now(),
	}
	get := forkdb.GetChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: msg.ID}
	del := forkdb.DeleteChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: msg.ID, ProviderCallID: "call_1"}

	denied := map[string]context.Context{"read-only reader": reader, "other member": other}
	for name, actor := range denied {
		_, err = fdb.InsertChatClientPendingCall(actor, insert)
		require.True(t, dbauthz.IsNotAuthorizedError(err), "%s inserts: %v", name, err)
	}
	_, err = fdb.InsertChatClientPendingCall(owner, insert)
	require.NoError(t, err)

	for name, actor := range denied {
		_, err = fdb.GetChatClientPendingCall(actor, get)
		require.True(t, dbauthz.IsNotAuthorizedError(err), "%s reads: %v", name, err)
	}
	row, err := fdb.GetChatClientPendingCall(owner, get)
	require.NoError(t, err)
	require.Equal(t, insert.Args, row.Args)

	for name, actor := range denied {
		_, err = fdb.DeleteChatClientPendingCall(actor, del)
		require.True(t, dbauthz.IsNotAuthorizedError(err), "%s deletes: %v", name, err)
	}
	n, err := fdb.DeleteChatClientPendingCall(owner, del)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)

	_, err = fdb.InsertChatClientPendingCall(owner, insert)
	require.NoError(t, err)
	for name, actor := range denied {
		_, err = fdb.DeleteChatClientPendingCalls(actor, chat.ID)
		require.True(t, dbauthz.IsNotAuthorizedError(err), "%s deletes all: %v", name, err)
	}
	n, err = fdb.DeleteChatClientPendingCalls(owner, chat.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
}

// TestChatNestedCallsLeaseExpiredRBAC proves with real roles that the list
// of expired nested calls, which spans chats, needs site-wide chat read:
// chatd lists the calls, while an organization admin and the owner of a
// listed chat cannot.
func TestChatNestedCallsLeaseExpiredRBAC(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	store, _ := dbtestutil.NewDB(t)
	db := dbauthz.New(store, rbac.NewAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, &slogtest.Options{
		IgnoreErrors: true,
	}), coderdtest.AccessControlStorePointer())
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	rawFDB, err := forkdb.From(store)
	require.NoError(t, err)

	org := dbgen.Organization(t, store, database.Organization{})
	subject := func(userID uuid.UUID, extra ...rbac.RoleIdentifier) rbac.Subject {
		roles := append([]rbac.RoleIdentifier{rbac.RoleMember(), rbac.ScopedRoleOrgMember(org.ID), rbac.ScopedRoleAgentsAccess(org.ID)}, extra...)
		return rbac.Subject{
			ID:     userID.String(),
			Roles:  must(rolestore.Expand(ctx, store, roles)),
			Groups: []string{org.ID.String()},
			Scope:  rbac.ExpandableScope(rbac.ScopeAll),
		}
	}
	ownerUser := dbgen.User(t, store, database.User{})
	adminUser := dbgen.User(t, store, database.User{})
	for _, u := range []database.User{ownerUser, adminUser} {
		_ = dbgen.OrganizationMember(t, store, database.OrganizationMember{OrganizationID: org.ID, UserID: u.ID})
	}
	owner := dbauthz.As(ctx, subject(ownerUser.ID))
	admin := dbauthz.As(ctx, subject(adminUser.ID, rbac.ScopedRoleOrgAdmin(org.ID)))

	model := dbgen.ChatModelConfig(t, store, database.ChatModelConfig{OrganizationID: org.ID})
	chat := dbgen.Chat(t, store, database.Chat{OrganizationID: org.ID, OwnerID: ownerUser.ID, LastModelConfigID: model.ID})
	msg := dbgen.ChatMessage(t, store, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	_, err = db.GetChatByID(admin, chat.ID)
	require.NoError(t, err, "the organization admin can read the chat")
	_, err = db.GetChatByID(owner, chat.ID)
	require.NoError(t, err, "the owner can read the chat")

	now := dbtime.Now()
	call, err := rawFDB.InsertChatNestedCall(ctx, forkdb.InsertChatNestedCallParams{
		RequestID:          uuid.New(),
		ProviderCallID:     "call_bash",
		ActorID:            ownerUser.ID,
		ProcessID:          "proc-1",
		ToolID:             "coder:list_templates",
		InputDigest:        make([]byte, 32),
		Input:              pqtype.NullRawMessage{RawMessage: []byte(`{}`), Valid: true},
		State:              "started",
		LeaseOwner:         uuid.NullUUID{UUID: uuid.New(), Valid: true},
		LeaseExpiresAt:     sql.NullTime{Time: now.Add(-time.Hour), Valid: true},
		Now:                now.Add(-2 * time.Hour),
		ChatID:             chat.ID,
		OrganizationID:     org.ID,
		AssistantMessageID: msg.ID,
	})
	require.NoError(t, err)

	arg := forkdb.ListChatNestedCallsLeaseExpiredParams{Now: now, LimitCount: 10}
	for name, actor := range map[string]context.Context{"organization admin": admin, "chat owner": owner} {
		_, err = fdb.ListChatNestedCallsLeaseExpired(actor, arg)
		require.True(t, dbauthz.IsNotAuthorizedError(err), "%s lists: %v", name, err)
	}
	//nolint:gocritic // The test proves chatd's site-wide access.
	calls, err := fdb.ListChatNestedCallsLeaseExpired(dbauthz.AsChatd(ctx), arg)
	require.NoError(t, err)
	require.Len(t, calls, 1)
	require.Equal(t, call.RequestID, calls[0].RequestID)
}

// TestChatClientPendingMarkerRBAC proves with real roles that the owner of a
// chat inserts, reads, claims and deletes the marker of its pending client
// call, and that neither a user the chat is shared with read-only nor another
// member of the organization can do any of it.
func TestChatClientPendingMarkerRBAC(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	store, _ := dbtestutil.NewDB(t)
	db := dbauthz.New(store, rbac.NewAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, &slogtest.Options{
		IgnoreErrors: true,
	}), coderdtest.AccessControlStorePointer())
	fdb, err := forkdb.From(db)
	require.NoError(t, err)

	org := dbgen.Organization(t, store, database.Organization{})
	subject := func(userID uuid.UUID) rbac.Subject {
		roles := []rbac.RoleIdentifier{rbac.RoleMember(), rbac.ScopedRoleOrgMember(org.ID), rbac.ScopedRoleAgentsAccess(org.ID)}
		return rbac.Subject{
			ID:     userID.String(),
			Roles:  must(rolestore.Expand(ctx, store, roles)),
			Groups: []string{org.ID.String()},
			Scope:  rbac.ExpandableScope(rbac.ScopeAll),
		}
	}
	ownerUser := dbgen.User(t, store, database.User{})
	readerUser := dbgen.User(t, store, database.User{})
	otherUser := dbgen.User(t, store, database.User{})
	for _, u := range []database.User{ownerUser, readerUser, otherUser} {
		_ = dbgen.OrganizationMember(t, store, database.OrganizationMember{OrganizationID: org.ID, UserID: u.ID})
	}
	owner := dbauthz.As(ctx, subject(ownerUser.ID))
	reader := dbauthz.As(ctx, subject(readerUser.ID))
	other := dbauthz.As(ctx, subject(otherUser.ID))

	model := dbgen.ChatModelConfig(t, store, database.ChatModelConfig{OrganizationID: org.ID})
	chat := dbgen.Chat(t, store, database.Chat{OrganizationID: org.ID, OwnerID: ownerUser.ID, LastModelConfigID: model.ID})
	msg := dbgen.ChatMessage(t, store, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	err = store.UpdateChatACLByID(ctx, database.UpdateChatACLByIDParams{
		ID:       chat.ID,
		UserACL:  database.ChatACL{readerUser.ID.String(): database.ChatACLEntry{Permissions: []policy.Action{policy.ActionRead}}},
		GroupACL: database.ChatACL{},
	})
	require.NoError(t, err)
	_, err = db.GetChatByID(reader, chat.ID)
	require.NoError(t, err, "the reader can read the chat")

	digest := make([]byte, 32)
	_, err = fdb.InsertChatClientPendingCall(owner, forkdb.InsertChatClientPendingCallParams{
		ChatID:              chat.ID,
		AssistantMessageID:  msg.ID,
		ProviderCallID:      "call_1",
		ToolName:            "coder_navigate",
		Args:                `{"path":"/"}`,
		OriginalInputDigest: digest,
		Now:                 dbtime.Now(),
	})
	require.NoError(t, err)

	insert := forkdb.InsertChatClientPendingMarkerParams{
		ChatID:              chat.ID,
		AssistantMessageID:  msg.ID,
		ProviderCallID:      "call_1",
		OriginalInputDigest: digest,
		Now:                 dbtime.Now(),
	}
	get := forkdb.GetChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: msg.ID}
	del := forkdb.DeleteChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: msg.ID, ProviderCallID: "call_1"}

	denied := map[string]context.Context{"read-only reader": reader, "other member": other}
	for name, actor := range denied {
		_, err = fdb.InsertChatClientPendingMarker(actor, insert)
		require.True(t, dbauthz.IsNotAuthorizedError(err), "%s inserts: %v", name, err)
	}
	_, err = fdb.InsertChatClientPendingMarker(owner, insert)
	require.NoError(t, err)

	for name, actor := range denied {
		_, err = fdb.GetChatClientPendingMarker(actor, get)
		require.True(t, dbauthz.IsNotAuthorizedError(err), "%s reads: %v", name, err)
	}
	row, err := fdb.GetChatClientPendingMarker(owner, get)
	require.NoError(t, err)
	require.Equal(t, "call_1", row.ProviderCallID)
	require.False(t, row.PostClaimID.Valid)

	claim := forkdb.ClaimChatClientPendingMarkerPostParams{
		PostClaimID:         uuid.New(),
		ChatID:              chat.ID,
		AssistantMessageID:  msg.ID,
		ProviderCallID:      "call_1",
		OriginalInputDigest: digest,
	}
	for name, actor := range denied {
		_, err = fdb.ClaimChatClientPendingMarkerPost(actor, claim)
		require.True(t, dbauthz.IsNotAuthorizedError(err), "%s claims: %v", name, err)
	}
	row, err = fdb.ClaimChatClientPendingMarkerPost(owner, claim)
	require.NoError(t, err)
	require.Equal(t, claim.PostClaimID, row.PostClaimID.UUID)

	for name, actor := range denied {
		_, err = fdb.DeleteChatClientPendingMarker(actor, del)
		require.True(t, dbauthz.IsNotAuthorizedError(err), "%s deletes: %v", name, err)
	}
	n, err := fdb.DeleteChatClientPendingMarker(owner, del)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)

	_, err = fdb.InsertChatClientPendingMarker(owner, insert)
	require.NoError(t, err)
	for name, actor := range denied {
		_, err = fdb.DeleteChatClientPendingMarkers(actor, chat.ID)
		require.True(t, dbauthz.IsNotAuthorizedError(err), "%s deletes all: %v", name, err)
	}
	n, err = fdb.DeleteChatClientPendingMarkers(owner, chat.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
}

// TestSandboxOperationRBAC proves with real roles that a caller of workspace
// A cannot touch the operation of B: naming B is not authorized, naming A
// finds no row.
func TestSandboxOperationRBAC(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	store, _ := dbtestutil.NewDB(t)
	db := dbauthz.New(store, rbac.NewAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, &slogtest.Options{
		IgnoreErrors: true,
	}), coderdtest.AccessControlStorePointer())
	fdb, err := forkdb.From(db)
	require.NoError(t, err)

	org := dbgen.Organization(t, store, database.Organization{})
	workspaceOf := func() (rbac.Subject, database.WorkspaceTable, database.WorkspaceBuild) {
		user := dbgen.User(t, store, database.User{})
		_ = dbgen.OrganizationMember(t, store, database.OrganizationMember{OrganizationID: org.ID, UserID: user.ID})
		resp := dbfake.WorkspaceBuild(t, store, database.WorkspaceTable{OrganizationID: org.ID, OwnerID: user.ID}).Do()
		return rbac.Subject{
			ID:     user.ID.String(),
			Roles:  must(rolestore.Expand(ctx, store, []rbac.RoleIdentifier{rbac.RoleMember(), rbac.ScopedRoleOrgMember(org.ID), rbac.ScopedRoleOrgWorkspaceAccess(org.ID)})),
			Groups: []string{org.ID.String()},
			Scope:  rbac.ExpandableScope(rbac.ScopeAll),
		}, resp.Workspace, resp.Build
	}
	subjectA, wsA, buildA := workspaceOf()
	subjectB, wsB, buildB := workspaceOf()
	asA := dbauthz.As(ctx, subjectA)
	asB := dbauthz.As(ctx, subjectB)

	_, err = fdb.InsertSandboxOperation(asA, forkdb.InsertSandboxOperationParams{ID: uuid.New(), WorkspaceBuildID: buildB.ID})
	require.True(t, dbauthz.IsNotAuthorizedError(err), "A files an intent for B's build: %v", err)
	_, err = fdb.InsertSandboxOperation(asA, forkdb.InsertSandboxOperationParams{ID: uuid.New(), WorkspaceBuildID: buildA.ID})
	require.NoError(t, err)
	opB, err := fdb.InsertSandboxOperation(asB, forkdb.InsertSandboxOperationParams{ID: uuid.New(), WorkspaceBuildID: buildB.ID})
	require.NoError(t, err)

	_, err = fdb.GetSandboxOperation(asA, opB.ID)
	require.True(t, dbauthz.IsNotAuthorizedError(err), "A reads B's operation: %v", err)
	_, err = fdb.ClaimSandboxOperation(asA, forkdb.ClaimSandboxOperationParams{ID: opB.ID, WorkspaceID: wsB.ID})
	require.True(t, dbauthz.IsNotAuthorizedError(err), "A claims naming B: %v", err)
	_, err = fdb.ClaimSandboxOperation(asA, forkdb.ClaimSandboxOperationParams{ID: opB.ID, WorkspaceID: wsA.ID})
	require.ErrorIs(t, err, sql.ErrNoRows, "A claims B's operation naming A")
	_, err = fdb.SupersedeSandboxOperations(asA, forkdb.SupersedeSandboxOperationsParams{WorkspaceID: wsB.ID, Generation: opB.Generation + 1})
	require.True(t, dbauthz.IsNotAuthorizedError(err), "A supersedes B's operations: %v", err)

	claimed, err := fdb.ClaimSandboxOperation(asB, forkdb.ClaimSandboxOperationParams{ID: opB.ID, WorkspaceID: wsB.ID})
	require.NoError(t, err)
	require.Equal(t, forkdb.SandboxOperationStatusClaimed, claimed.Status)
	_, err = fdb.CompleteSandboxOperation(asA, forkdb.CompleteSandboxOperationParams{ID: opB.ID, WorkspaceID: wsA.ID, Status: forkdb.SandboxOperationStatusDone})
	require.ErrorIs(t, err, sql.ErrNoRows, "A completes B's operation naming A")

	// The built-in provisioner daemon acts on every workspace.
	done, err := fdb.CompleteSandboxOperation(dbauthz.AsProvisionerd(ctx), forkdb.CompleteSandboxOperationParams{ID: opB.ID, WorkspaceID: wsB.ID, Status: forkdb.SandboxOperationStatusDone})
	require.NoError(t, err)
	require.Equal(t, forkdb.SandboxOperationStatusDone, done.Status)
}

func pluginPackObject(pack forkdb.PluginPack) rbac.Object {
	return rbac.ResourceOrganizationSkill.WithID(pack.ID).InOrg(pack.OrganizationID)
}

// TestForkQuerierChatdSkipsChatPreReads proves that a subject with site-wide
// chat permission (chatd, system-restricted) authorizes the fork chat
// queries in memory and issues no chat, wake-up, workflow run or workflow
// step pre-read (fork issue #292). The counting store fails the site-wide
// subtests when a pre-read comes back, which is the negative control that a
// regression restores and the test catches. A member still takes the
// pre-read path and is still denied on another user's chat.
func TestForkQuerierChatdSkipsChatPreReads(t *testing.T) {
	t.Parallel()

	chat := testutil.Fake(t, gofakeit.New(0), database.Chat{})
	wakeup := testutil.Fake(t, gofakeit.New(1), forkdb.ChatWakeup{ChatID: chat.ID})
	run := testutil.Fake(t, gofakeit.New(2), forkdb.WorkflowRun{ChatID: chat.ID})
	step := testutil.Fake(t, gofakeit.New(3), forkdb.WorkflowStep{RunID: run.ID})

	// cases run the fork methods that authorize through a chat. run calls
	// the method under test on the wrapped store.
	cases := []struct {
		name string
		run  func(ctx context.Context, fdb forkdb.Store) error
	}{
		{name: "InsertChatSubagent", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.InsertChatSubagent(ctx, forkdb.InsertChatSubagentParams{ChatID: chat.ID})
			return err
		}},
		{name: "GetChatTodosByChatID", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.GetChatTodosByChatID(ctx, chat.ID)
			return err
		}},
		{name: "GetChatPinnedSkillsByChatID", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.GetChatPinnedSkillsByChatID(ctx, chat.ID)
			return err
		}},
		{name: "GetChatSubagentByChatID", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.GetChatSubagentByChatID(ctx, chat.ID)
			return err
		}},
		{name: "ListPendingChatDescendantQuestionsByRoot", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.ListPendingChatDescendantQuestionsByRoot(ctx, chat.ID)
			return err
		}},
		{name: "GetChatWakeupByID", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.GetChatWakeupByID(ctx, wakeup.ID)
			return err
		}},
		{name: "UpdateChatWakeupRun", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.UpdateChatWakeupRun(ctx, forkdb.UpdateChatWakeupRunParams{ID: wakeup.ID})
			return err
		}},
		{name: "InsertChatWakeupRun", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.InsertChatWakeupRun(ctx, forkdb.InsertChatWakeupRunParams{WakeupID: wakeup.ID})
			return err
		}},
		{name: "MarkChatWakeupWatchDelivered", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.MarkChatWakeupWatchDelivered(ctx, forkdb.MarkChatWakeupWatchDeliveredParams{WakeupID: wakeup.ID})
			return err
		}},
		{name: "ListChildChatIDsWithOpenWakeupWatches", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.ListChildChatIDsWithOpenWakeupWatches(ctx, chat.ID)
			return err
		}},
		{name: "GetWorkflowRun", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.GetWorkflowRun(ctx, run.ID)
			return err
		}},
		{name: "GetWorkflowStep", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.GetWorkflowStep(ctx, step.ID)
			return err
		}},
		{name: "GetWorkflowStepsByRun", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.GetWorkflowStepsByRun(ctx, run.ID)
			return err
		}},
		{name: "InsertWorkflowStep", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.InsertWorkflowStep(ctx, forkdb.InsertWorkflowStepParams{RunID: run.ID})
			return err
		}},
		{name: "ClaimWorkflowRun", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.ClaimWorkflowRun(ctx, forkdb.ClaimWorkflowRunParams{ID: run.ID})
			return err
		}},
		{name: "UpdateWorkflowRunPhases", run: func(ctx context.Context, fdb forkdb.Store) error {
			return fdb.UpdateWorkflowRunPhases(ctx, forkdb.UpdateWorkflowRunPhasesParams{ID: run.ID})
		}},
		{name: "UpdateWorkflowRunStatus", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.UpdateWorkflowRunStatus(ctx, forkdb.UpdateWorkflowRunStatusParams{ID: run.ID})
			return err
		}},
		{name: "UpdateWorkflowStep", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.UpdateWorkflowStep(ctx, forkdb.UpdateWorkflowStepParams{ID: step.ID})
			return err
		}},
		{name: "FailOpenWorkflowStepsOfRun", run: func(ctx context.Context, fdb forkdb.Store) error {
			_, err := fdb.FailOpenWorkflowStepsOfRun(ctx, forkdb.FailOpenWorkflowStepsOfRunParams{RunID: run.ID})
			return err
		}},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// chatd and system-restricted hold site-wide chat permission:
			// chatd drives the wake-up worker and the generation step, the
			// system-restricted subject is the workflow journal's caller.
			siteWide := []struct {
				name string
				ctx  context.Context
			}{
				{"chatd", dbauthz.AsChatd(context.Background())},
				{"system-restricted", dbauthz.AsSystemRestricted(context.Background())},
			}
			for _, sw := range siteWide {
				sw := sw
				t.Run(sw.name, func(t *testing.T) {
					t.Parallel()

					counts, az := countingForkStores(t, chat, wakeup, run, step)
					fq := az.(forkdb.Wrapper).ForkWrap(counts.fdb)

					err := tc.run(sw.ctx, fq)
					require.NoError(t, err)

					// The chat read is the only true pre-read for every
					// case. The wake-up, run and step reads are pre-reads
					// only for callers that discard the row: the Get*
					// methods return it, so their single call is the query
					// itself.
					require.Zero(t, counts.get("GetChatByID"),
						"%s must not pre-read the chat with %s: %d calls", tc.name, sw.name, counts.get("GetChatByID"))
					for _, m := range []string{"GetChatWakeupByID", "GetWorkflowRun", "GetWorkflowStep"} {
						if m == tc.name || (tc.name == "UpdateWorkflowStep" && m == "GetWorkflowStep") {
							require.Equal(t, int64(1), counts.get(m),
								"%s must call %s exactly once for the row itself", tc.name, m)
							continue
						}
						require.Zero(t, counts.get(m),
							"%s must not pre-read %s with %s: %d calls", tc.name, m, sw.name, counts.get(m))
					}
				})
			}

			t.Run("member-denied", func(t *testing.T) {
				t.Parallel()

				counts, az := countingForkStores(t, chat, wakeup, run, step)
				fq := az.(forkdb.Wrapper).ForkWrap(counts.fdb)

				// A member of another organization cannot read the chat:
				// chat.RBACObject is InOrg(chat.OrganizationID), and the
				// member subject has no org membership.
				member := rbac.Subject{
					ID:     uuid.NewString(),
					Roles:  rbac.RoleIdentifiers{rbac.RoleMember()},
					Groups: []string{},
					Scope:  rbac.ScopeAll,
				}
				ctx := dbauthz.As(context.Background(), member)
				err := tc.run(ctx, fq)
				require.True(t, dbauthz.IsNotAuthorizedError(err),
					"member must be denied another user's chat, got: %v", err)

				// The member still pays the pre-read that denies them:
				// the chat read always runs, and the wake-up, run or step
				// read runs when the slow path needs it to find the chat.
				readsChatID := counts.get("GetChatByID")
				require.Equal(t, int64(1), readsChatID, "the chat pre-read must run for a member")
				switch tc.name {
				case "InsertChatSubagent", "GetChatTodosByChatID",
					"GetChatPinnedSkillsByChatID", "GetChatSubagentByChatID",
					"ListChildChatIDsWithOpenWakeupWatches",
					"ListPendingChatDescendantQuestionsByRoot":
					require.Zero(t, counts.get("GetChatWakeupByID"))
					require.Zero(t, counts.get("GetWorkflowRun"))
					require.Zero(t, counts.get("GetWorkflowStep"))
				case "GetChatWakeupByID",
					"UpdateChatWakeupRun", "InsertChatWakeupRun",
					"MarkChatWakeupWatchDelivered":
					require.Equal(t, int64(1), counts.get("GetChatWakeupByID"))
					require.Zero(t, counts.get("GetWorkflowRun"))
					require.Zero(t, counts.get("GetWorkflowStep"))
				case "GetWorkflowRun", "GetWorkflowStepsByRun",
					"InsertWorkflowStep", "UpdateWorkflowRunPhases",
					"UpdateWorkflowRunStatus", "ClaimWorkflowRun",
					"FailOpenWorkflowStepsOfRun":
					require.Zero(t, counts.get("GetChatWakeupByID"))
					require.Equal(t, int64(1), counts.get("GetWorkflowRun"))
					require.Zero(t, counts.get("GetWorkflowStep"))
				case "GetWorkflowStep":
					require.Zero(t, counts.get("GetChatWakeupByID"))
					require.Equal(t, int64(1), counts.get("GetWorkflowRun"))
					require.Equal(t, int64(1), counts.get("GetWorkflowStep"))
				case "UpdateWorkflowStep":
					// The step read survives the fast path on purpose: a
					// deleted step must answer an error, not 0 rows, which
					// means the row kept its report. The member still pays
					// the run read to find the chat; the chatd fast path
					// skips it.
					require.Zero(t, counts.get("GetChatWakeupByID"))
					require.Equal(t, int64(1), counts.get("GetWorkflowRun"))
					require.Equal(t, int64(1), counts.get("GetWorkflowStep"))
				}
			})
		})
	}
}

// forkCounts records the calls of the counting fork store methods.
type forkCounts struct {
	mu    sync.Mutex
	calls map[string]int64
	fdb   forkdb.Store
	db    database.Store
}

func (c *forkCounts) add(method string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls[method]++
}

func (c *forkCounts) get(method string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[method]
}

// countingForkStores wraps the mocks so the counting methods return the
// fixture rows. The wrapped methods the tests exercise are GetChatByID on
// the upstream store and the three fork pre-reads.
func countingForkStores(t *testing.T, chat database.Chat, wakeup forkdb.ChatWakeup, run forkdb.WorkflowRun, step forkdb.WorkflowStep) (*forkCounts, database.Store) {
	t.Helper()

	ctrl := gomock.NewController(t)
	mDB := dbmock.NewMockStore(ctrl)
	fdbMock := forkdbmock.NewMockStore(ctrl)

	mDB.EXPECT().Wrappers().Return([]string{}).AnyTimes()
	mDB.EXPECT().GetChatByID(gomock.Any(), chat.ID).Return(chat, nil).AnyTimes()
	fdbMock.EXPECT().GetChatWakeupByID(gomock.Any(), wakeup.ID).Return(wakeup, nil).AnyTimes()
	fdbMock.EXPECT().GetWorkflowRun(gomock.Any(), run.ID).Return(run, nil).AnyTimes()
	fdbMock.EXPECT().GetWorkflowStep(gomock.Any(), step.ID).Return(step, nil).AnyTimes()
	// The queries after authorization succeed so a denied member is the
	// only possible failure.
	fdbMock.EXPECT().InsertChatSubagent(gomock.Any(), gomock.Any()).Return(forkdb.ChatSubagent{}, nil).AnyTimes()
	fdbMock.EXPECT().GetChatTodosByChatID(gomock.Any(), chat.ID).Return(forkdb.ChatTodo{}, nil).AnyTimes()
	fdbMock.EXPECT().GetChatPinnedSkillsByChatID(gomock.Any(), chat.ID).Return(nil, nil).AnyTimes()
	fdbMock.EXPECT().GetChatSubagentByChatID(gomock.Any(), chat.ID).Return(forkdb.ChatSubagent{}, nil).AnyTimes()
	fdbMock.EXPECT().ListPendingChatDescendantQuestionsByRoot(gomock.Any(), chat.ID).Return(nil, nil).AnyTimes()
	fdbMock.EXPECT().UpdateChatWakeupRun(gomock.Any(), gomock.Any()).Return(wakeup, nil).AnyTimes()
	fdbMock.EXPECT().InsertChatWakeupRun(gomock.Any(), gomock.Any()).Return(forkdb.ChatWakeupRun{}, nil).AnyTimes()
	fdbMock.EXPECT().MarkChatWakeupWatchDelivered(gomock.Any(), gomock.Any()).Return(forkdb.ChatWakeupWatch{}, nil).AnyTimes()
	fdbMock.EXPECT().ListChildChatIDsWithOpenWakeupWatches(gomock.Any(), chat.ID).Return(nil, nil).AnyTimes()
	fdbMock.EXPECT().GetWorkflowStepsByRun(gomock.Any(), run.ID).Return(nil, nil).AnyTimes()
	fdbMock.EXPECT().InsertWorkflowStep(gomock.Any(), gomock.Any()).Return(int64(1), nil).AnyTimes()
	fdbMock.EXPECT().ClaimWorkflowRun(gomock.Any(), gomock.Any()).Return(run, nil).AnyTimes()
	fdbMock.EXPECT().UpdateWorkflowRunPhases(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	fdbMock.EXPECT().UpdateWorkflowRunStatus(gomock.Any(), gomock.Any()).Return(int64(1), nil).AnyTimes()
	fdbMock.EXPECT().UpdateWorkflowStep(gomock.Any(), gomock.Any()).Return(int64(1), nil).AnyTimes()
	fdbMock.EXPECT().FailOpenWorkflowStepsOfRun(gomock.Any(), gomock.Any()).Return(int64(0), nil).AnyTimes()

	az := dbauthz.New(mDB, rbac.NewAuthorizer(prometheus.NewRegistry()), slog.Make(), coderdtest.AccessControlStorePointer())

	c := &forkCounts{calls: map[string]int64{}}
	c.fdb = &countingForkStore{MockStore: fdbMock, c: c}
	c.db = &countingDBStore{MockStore: mDB, c: c}

	// dbauthz.New takes database.Store, so hand it the counting wrapper of
	// the mock to count its GetChatByID pre-reads too.
	wrapped := dbauthz.New(c.db, rbac.NewAuthorizer(prometheus.NewRegistry()), slog.Make(), coderdtest.AccessControlStorePointer())
	_ = az
	return c, wrapped
}

// countingDBStore counts the upstream store calls that the fork wrappers
// use as pre-reads.
type countingDBStore struct {
	*dbmock.MockStore
	c *forkCounts
}

func (s *countingDBStore) GetChatByID(ctx context.Context, id uuid.UUID) (database.Chat, error) {
	s.c.add("GetChatByID")
	return s.MockStore.GetChatByID(ctx, id)
}

// countingForkStore counts the fork store calls that the fork wrappers use
// as pre-reads.
type countingForkStore struct {
	*forkdbmock.MockStore
	c *forkCounts
}

func (s *countingForkStore) GetChatWakeupByID(ctx context.Context, id uuid.UUID) (forkdb.ChatWakeup, error) {
	s.c.add("GetChatWakeupByID")
	return s.MockStore.GetChatWakeupByID(ctx, id)
}

func (s *countingForkStore) GetWorkflowRun(ctx context.Context, id uuid.UUID) (forkdb.WorkflowRun, error) {
	s.c.add("GetWorkflowRun")
	return s.MockStore.GetWorkflowRun(ctx, id)
}

func (s *countingForkStore) GetWorkflowStep(ctx context.Context, id uuid.UUID) (forkdb.WorkflowStep, error) {
	s.c.add("GetWorkflowStep")
	return s.MockStore.GetWorkflowStep(ctx, id)
}

// TestForkActsOnAllChatsMatchesRoles guards the fork chat fast path's
// invariant: the chatd and system-restricted subject types must keep
// site-wide chat permission in their roles. actsOnAllChats trusts the
// subject type without evaluating policy, so a role that loses the chat
// grant would otherwise let the fast path allow calls the object-level
// check would deny.
func TestForkActsOnAllChatsMatchesRoles(t *testing.T) {
	t.Parallel()

	az := rbac.NewAuthorizer(prometheus.NewRegistry())
	obj := database.Chat{
		OwnerID:        uuid.New(),
		OrganizationID: uuid.New(),
	}.RBACObject()

	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"chatd", dbauthz.AsChatd(context.Background())},
		{"system-restricted", dbauthz.AsSystemRestricted(context.Background())},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			act, _ := dbauthz.ActorFromContext(tc.ctx)
			for _, action := range []policy.Action{policy.ActionRead, policy.ActionUpdate} {
				err := az.Authorize(tc.ctx, act, action, obj)
				require.NoError(t, err,
					"%s must keep %s on chats site-wide, or actsOnAllChats grants silently", tc.name, action)
			}
		})
	}

	t.Run("member-denied", func(t *testing.T) {
		t.Parallel()

		member := rbac.Subject{
			ID:     uuid.NewString(),
			Roles:  rbac.RoleIdentifiers{rbac.RoleMember()},
			Groups: []string{},
			Scope:  rbac.ScopeAll,
		}
		ctx := dbauthz.As(context.Background(), member)
		act, _ := dbauthz.ActorFromContext(ctx)
		err := az.Authorize(ctx, act, policy.ActionRead, obj)
		require.Error(t, err, "a member must not hold site-wide chat permission")
	})
}
