package forkdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/testutil"
)

// TestCountChatUserNotificationsSincePlan checks that the count, which runs
// on every notify_user call, reads the index of one chat rather than a table
// that grows with every notification of the deployment.
func TestCountChatUserNotificationsSincePlan(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := wakeupTestChat(t, db)
	other := wakeupTestChat(t, db)
	now := dbtime.Now()

	_, err := sqlDB.ExecContext(ctx, `
		INSERT INTO chat_user_notifications (chat_id, created_at)
		SELECT $1, now() - make_interval(secs => g)
		FROM generate_series(1, 10000) g`, other.ID)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, "ANALYZE chat_user_notifications")
	require.NoError(t, err)
	var raw []byte
	require.NoError(t, sqlDB.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+countChatUserNotificationsSince, chat.ID, now.Add(-time.Hour)).Scan(&raw))
	var plan []struct {
		Plan planNode `json:"Plan"`
	}
	require.NoError(t, json.Unmarshal(raw, &plan))
	require.Len(t, plan, 1)
	var relations, seqScans []string
	plan[0].Plan.walk(func(node planNode) {
		if node.RelationName != "" {
			relations = append(relations, node.RelationName)
		}
		if node.NodeType == "Seq Scan" {
			seqScans = append(seqScans, node.RelationName)
		}
	})
	require.Equal(t, []string{"chat_user_notifications"}, relations, "plan:\n%s", raw)
	require.Empty(t, seqScans, "plan:\n%s", raw)
}

// TestDeleteOldChatUserNotificationsBatchPlan checks that one purge call
// finds its batch of rows older than a day through an index rather than a
// scan of every recent notification or of the kept rows of tool calls.
func TestDeleteOldChatUserNotificationsBatchPlan(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	ctx := testutil.Context(t, testutil.WaitSuperLong)
	chat := wakeupTestChat(t, db)

	_, err := sqlDB.ExecContext(ctx, `
		INSERT INTO chat_user_notifications (chat_id, created_at)
		SELECT $1, now() - make_interval(secs => g)
		FROM generate_series(1, 10000) g`, chat.ID)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO chat_user_notifications (chat_id, created_at, tool_call_id)
		SELECT $1, now() - make_interval(days => 2, secs => g), gen_random_uuid()
		FROM generate_series(1, 10000) g`, chat.ID)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, "ANALYZE chat_user_notifications")
	require.NoError(t, err)
	var raw []byte
	require.NoError(t, sqlDB.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+deleteOldChatUserNotifications, 1000).Scan(&raw))
	var plan []struct {
		Plan planNode `json:"Plan"`
	}
	require.NoError(t, json.Unmarshal(raw, &plan))
	require.Len(t, plan, 1)
	var seqScans, indexes []string
	plan[0].Plan.walk(func(node planNode) {
		if node.NodeType == "Seq Scan" {
			seqScans = append(seqScans, node.RelationName)
		}
		if node.RelationName == "chat_user_notifications" && node.IndexName != "" {
			indexes = append(indexes, node.IndexName)
		}
	})
	require.Empty(t, seqScans, "plan:\n%s", raw)
	require.Contains(t, indexes, "chat_user_notifications_purge_idx", "plan:\n%s", raw)
}

// wakeupTestChat creates a chat with its own organization, owner and model
// config, the fixture every forkdb test that inserts a chat uses. It uses
// the upstream queries directly because dbgen imports forkdb, which an
// internal test may not.
func wakeupTestChat(t *testing.T, db database.Store) database.Chat {
	t.Helper()
	ctx := context.Background()
	now := dbtime.Now()
	org, err := db.InsertOrganization(ctx, database.InsertOrganizationParams{
		ID:                    uuid.New(),
		Name:                  "org-" + uuid.NewString(),
		DisplayName:           "org-" + uuid.NewString(),
		Description:           "org-" + uuid.NewString(),
		Icon:                  "",
		CreatedAt:             now,
		UpdatedAt:             now,
		DefaultOrgMemberRoles: []string{"organization-workspace-access", "agents-access"},
	})
	require.NoError(t, err, "insert organization")
	user, err := db.InsertUser(ctx, database.InsertUserParams{
		ID:             uuid.New(),
		Email:          uuid.NewString() + "@test.local",
		Username:       "user-" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		Name:           "user-" + uuid.NewString(),
		HashedPassword: []byte(""),
		CreatedAt:      now,
		UpdatedAt:      now,
		RBACRoles:      []string{},
		LoginType:      database.LoginTypePassword,
		Status:         string(database.UserStatusActive),
	})
	require.NoError(t, err, "insert user")
	cfg, err := db.InsertChatModelConfig(ctx, database.InsertChatModelConfigParams{
		Model:                "gpt-4o-mini",
		DisplayName:          "Test Model",
		Enabled:              true,
		ContextLimit:         128000,
		CompressionThreshold: 70,
		Options:              json.RawMessage(`{}`),
		AIProviderID:         uuid.NullUUID{UUID: wakeupTestProvider(ctx, t, db).ID, Valid: true},
		OrganizationID:       org.ID,
		GroupACL:             database.ChatACL{org.ID.String(): {Permissions: []policy.Action{policy.ActionRead}}},
		UserACL:              database.ChatACL{},
	})
	require.NoError(t, err, "insert chat model config")
	chat, err := db.InsertChat(ctx, database.InsertChatParams{
		OrganizationID:    org.ID,
		OwnerID:           user.ID,
		LastModelConfigID: cfg.ID,
		Title:             "test chat",
		Status:            database.ChatStatusWaiting,
		ClientType:        database.ChatClientTypeUi,
	})
	require.NoError(t, err, "insert chat")
	return chat
}

// wakeupTestProvider reuses or creates the openai provider the model config
// of wakeupTestChat needs.
func wakeupTestProvider(ctx context.Context, t *testing.T, db database.Store) database.AIProvider {
	t.Helper()
	providers, err := db.GetAIProviders(ctx, database.GetAIProvidersParams{IncludeDisabled: true})
	require.NoError(t, err, "get ai providers")
	var provider database.AIProvider
	for _, candidate := range providers {
		if candidate.Type != database.AIProviderTypeOpenai {
			continue
		}
		if provider.ID == uuid.Nil || candidate.CreatedAt.After(provider.CreatedAt) {
			provider = candidate
		}
	}
	if provider.ID != uuid.Nil {
		return provider
	}
	id := uuid.New()
	name := "provider-" + uuid.NewString()
	provider, err = db.InsertAIProvider(ctx, database.InsertAIProviderParams{
		ID:          id,
		Type:        database.AIProviderTypeOpenai,
		Name:        name,
		DisplayName: sql.NullString{String: name, Valid: true},
		Icon:        "",
		Enabled:     true,
		BaseUrl:     "invalid://test.invalid/",
	})
	require.NoError(t, err, "insert ai provider")
	return provider
}

// insertEventsWakeup inserts an events wake-up of chat that runs now and
// expires in an hour.
func insertEventsWakeup(ctx context.Context, t *testing.T, fdb Store, chat database.Chat) ChatWakeup {
	t.Helper()
	now := dbtime.Now()
	wakeup, err := fdb.InsertChatWakeup(ctx, InsertChatWakeupParams{
		ID:        uuid.New(),
		ChatID:    chat.ID,
		CreatedBy: chat.OwnerID,
		Source:    "wait_for_events",
		Kind:      ChatWakeupKindEvents,
		Prompt:    "continue",
		Timezone:  "UTC",
		Status:    ChatWakeupStatusActive,
		NextRunAt: sql.NullTime{Time: now, Valid: true},
		ExpiresAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
		CreatedAt: now,
		UpdatedAt: now,
	})
	require.NoError(t, err)
	return wakeup
}
