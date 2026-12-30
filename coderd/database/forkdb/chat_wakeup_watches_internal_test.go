package forkdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/testutil"
)

// mustFrom returns the fork queries of db, which a plan test needs to seed
// the live wake-up and claim its watch.
func mustFrom(t *testing.T, db database.Store) Store {
	t.Helper()
	fdb, err := From(db)
	require.NoError(t, err)
	return fdb
}

// insertTemplateMessage inserts one assistant message of chat, like dbgen
// would, so a copy of it can seed the other chats. chatprompt imports the
// forkdb wrappers, so the content version 1 is inlined.
func insertTemplateMessage(t *testing.T, db database.Store, chatID uuid.UUID) {
	t.Helper()
	_, err := db.InsertChatMessages(context.Background(), database.InsertChatMessagesParams{
		ChatID:         chatID,
		Role:           []database.ChatMessageRole{database.ChatMessageRoleAssistant},
		Content:        []string{"[]"},
		ContentVersion: []int16{1},
		Visibility:     []database.ChatMessageVisibility{database.ChatMessageVisibilityBoth},
		Compressed:     []bool{false},
	})
	require.NoError(t, err, "insert chat message")
}

// TestListReadyChatWakeupWatchesPlan checks that the poll of the whole
// deployment and the sweep of the waker stay cheap when nothing waits: with
// 10,000 finished wake-ups and no open watch, their plans read no table in
// full.
func TestListReadyChatWakeupWatchesPlan(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	ctx := testutil.Context(t, testutil.WaitSuperLong)

	template := wakeupTestChat(t, db)
	// dbgen imports forkdb, so this internal test seeds the template message
	// through the upstream queries directly.
	insertTemplateMessage(t, db, template.ID)
	// One chat per wake-up, each with a message, copied from the template.
	_, err := sqlDB.ExecContext(ctx, `
		INSERT INTO chats
		SELECT (jsonb_populate_record(c, jsonb_build_object('id', gen_random_uuid()))).*
		FROM chats c, generate_series(1, 10000)
		WHERE c.id = $1`, template.ID)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO chat_messages
		SELECT (jsonb_populate_record(m, jsonb_build_object(
			'id', nextval(pg_get_serial_sequence('chat_messages', 'id')),
			'chat_id', c.id,
			'revision', NULL))).*
		FROM chats c, chat_messages m
		WHERE m.chat_id = $1 AND c.id <> $1`, template.ID)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO chat_wakeups (id, chat_id, organization_id, created_by, source, kind, prompt, status, status_reason, expires_at)
		SELECT gen_random_uuid(), c.id, c.organization_id, c.owner_id, 'wait_for_events', 'events', 'p', 'completed', 'done', now()
		FROM chats c
		WHERE c.id <> $1`, template.ID)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO chat_wakeup_watches (id, wakeup_id, chat_id, organization_id, kind, ordinal, child_chat_id, delivered_at, deliveries)
		SELECT gen_random_uuid(), w.id, w.chat_id, w.organization_id, 'child_done', 0, $1, now(), 1
		FROM chat_wakeups w`, template.ID)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, "ANALYZE chats, chat_messages, chat_wakeups, chat_wakeup_watches")
	require.NoError(t, err)

	var count int
	require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM chat_wakeups WHERE status = 'completed'").Scan(&count))
	require.Equal(t, 10000, count)

	for _, q := range []struct {
		name string
		sql  string
		args []any
	}{
		{"ListReadyChatWakeupWatches", listReadyChatWakeupWatches, []any{nil, nil, 100}},
		{"ListDueChatWakeups", listDueChatWakeups, []any{nil, dbtime.Now(), time.Time{}, uuid.Nil, true, 64}},
	} {
		var raw []byte
		require.NoError(t, sqlDB.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+q.sql, q.args...).Scan(&raw), q.name)
		var plan []struct {
			Plan planNode `json:"Plan"`
		}
		require.NoError(t, json.Unmarshal(raw, &plan))
		require.Len(t, plan, 1)
		// chat_descendant_questions stays empty here, so a scan of it costs
		// nothing and the planner may pick one.
		var scans []string
		plan[0].Plan.walk(func(node planNode) {
			if node.NodeType != "Seq Scan" {
				return
			}
			switch node.RelationName {
			case "chat_wakeups", "chats", "chat_messages", "chat_wakeup_watches":
				scans = append(scans, node.RelationName)
			}
		})
		require.Empty(t, scans, "%s: sequential scans in plan:\n%s", q.name, raw)
	}
}

// TestClaimDuePullRequestWatchesPlan checks that the claim of the pull
// request poller, which every replica runs every 15 seconds, stays cheap
// when ended wake-ups leave their pull request watches open: with 10,000 of
// them, the claim takes only the watch of the active wake-up, and its plan
// reads no table in full.
func TestClaimDuePullRequestWatchesPlan(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitSuperLong)

	template := wakeupTestChat(t, db)
	_, err := sqlDB.ExecContext(ctx, `
		INSERT INTO chats
		SELECT (jsonb_populate_record(c, jsonb_build_object('id', gen_random_uuid()))).*
		FROM chats c, generate_series(1, 10000)
		WHERE c.id = $1`, template.ID)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO chat_wakeups (id, chat_id, organization_id, created_by, source, kind, prompt, status, status_reason, expires_at)
		SELECT gen_random_uuid(), c.id, c.organization_id, c.owner_id, 'wait_for_events', 'events', 'p',
			(ARRAY['completed', 'canceled', 'paused']::chat_wakeup_status[])[1 + (row_number() OVER ()) % 3], 'done', now() + interval '1 hour'
		FROM chats c
		WHERE c.id <> $1`, template.ID)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO chat_wakeup_watches (id, wakeup_id, chat_id, organization_id, kind, ordinal, pull_request_url)
		SELECT gen_random_uuid(), w.id, w.chat_id, w.organization_id, 'pull_request', 0, 'https://github.com/o/r/pull/1'
		FROM chat_wakeups w`)
	require.NoError(t, err)
	live := insertEventsWakeup(ctx, t, fdb, template)
	watch, err := fdb.InsertChatWakeupWatch(ctx, InsertChatWakeupWatchParams{
		ID: uuid.New(), WakeupID: live.ID, Kind: ChatWakeupWatchKindPullRequest,
		PullRequestUrl: sql.NullString{String: "https://github.com/o/r/pull/1", Valid: true}, Spec: json.RawMessage(`{}`), CreatedAt: dbtime.Now(),
	})
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, "ANALYZE chats, chat_wakeups, chat_wakeup_watches")
	require.NoError(t, err)

	var count int
	require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM chat_wakeup_watches WHERE delivered_at IS NULL").Scan(&count))
	require.Equal(t, 10001, count)

	now := dbtime.Now()
	var raw []byte
	require.NoError(t, sqlDB.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+claimDuePullRequestWatches, now, 25, now.Add(5*time.Minute)).Scan(&raw))
	var plan []struct {
		Plan planNode `json:"Plan"`
	}
	require.NoError(t, json.Unmarshal(raw, &plan))
	require.Len(t, plan, 1)
	var scans []string
	plan[0].Plan.walk(func(node planNode) {
		if node.NodeType != "Seq Scan" {
			return
		}
		switch node.RelationName {
		case "chat_wakeups", "chats", "chat_wakeup_watches":
			scans = append(scans, node.RelationName)
		}
	})
	require.Empty(t, scans, "sequential scans in plan:\n%s", raw)

	claimed, err := fdb.ClaimDuePullRequestWatches(ctx, ClaimDuePullRequestWatchesParams{
		Now: now, LimitCount: 25, LeaseUntil: now.Add(5 * time.Minute),
	})
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.Equal(t, watch.ID, claimed[0].ID)
}
