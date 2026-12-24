package forkdb_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

func nestedCallParams(chat database.Chat, msg database.ChatMessage, now time.Time) forkdb.InsertChatNestedCallParams {
	requestID := uuid.New()
	digest := sha256.Sum256(append(requestID[:], []byte(`{"q":1}`)...))
	return forkdb.InsertChatNestedCallParams{
		RequestID:          requestID,
		ProviderCallID:     "call_outer",
		ActorID:            chat.OwnerID,
		ToolID:             "coder:list_templates",
		InputDigest:        digest[:],
		Input:              pqtype.NullRawMessage{RawMessage: json.RawMessage(`{"q":1}`), Valid: true},
		State:              "started",
		LeaseOwner:         uuid.NullUUID{UUID: uuid.New(), Valid: true},
		LeaseExpiresAt:     sql.NullTime{Time: now.Add(time.Minute), Valid: true},
		Now:                now,
		ChatID:             chat.ID,
		OrganizationID:     chat.OrganizationID,
		AssistantMessageID: msg.ID,
	}
}

// TestChatNestedCallInsert proves the insert binds a call only to a live
// assistant message of a chat that is not archived, and that a second insert
// of a request ID returns no row and keeps the first binding.
func TestChatNestedCallInsert(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	now := dbtime.Now()
	chat := wakeupTestChat(t, db)
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})

	params := nestedCallParams(chat, msg, now)
	call, err := fdb.InsertChatNestedCall(ctx, params)
	require.NoError(t, err)
	require.Equal(t, int64(1), call.Fence)
	require.Equal(t, int64(1), call.LastSeq)
	require.JSONEq(t, `[]`, string(call.Associations))

	again := params
	again.ToolID = "coder:delete_workspace"
	_, err = fdb.InsertChatNestedCall(ctx, again)
	require.ErrorIs(t, err, sql.ErrNoRows, "a second insert of a request ID inserts nothing")
	got, err := fdb.GetChatNestedCall(ctx, forkdb.GetChatNestedCallParams{RequestID: params.RequestID, ChatID: chat.ID})
	require.NoError(t, err)
	require.Equal(t, params.ToolID, got.ToolID, "the first binding holds")

	// Two identical calls with distinct request IDs are two rows.
	twin := params
	twin.RequestID = uuid.New()
	_, err = fdb.InsertChatNestedCall(ctx, twin)
	require.NoError(t, err)

	user := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleUser})
	wrongRole := nestedCallParams(chat, user, now)
	_, err = fdb.InsertChatNestedCall(ctx, wrongRole)
	require.ErrorIs(t, err, sql.ErrNoRows, "a user message holds no bash call")

	wrongOrg := nestedCallParams(chat, msg, now)
	wrongOrg.OrganizationID = uuid.New()
	_, err = fdb.InsertChatNestedCall(ctx, wrongOrg)
	require.ErrorIs(t, err, sql.ErrNoRows)

	other := wakeupTestChat(t, db)
	wrongChat := nestedCallParams(other, msg, now)
	_, err = fdb.InsertChatNestedCall(ctx, wrongChat)
	require.ErrorIs(t, err, sql.ErrNoRows, "the message belongs to another chat")

	deleted := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_messages SET deleted = true WHERE id = $1", deleted.ID)
	require.NoError(t, err)
	_, err = fdb.InsertChatNestedCall(ctx, nestedCallParams(chat, deleted, now))
	require.ErrorIs(t, err, sql.ErrNoRows, "a deleted message takes no new call")

	archived := wakeupTestChat(t, db)
	archivedMsg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: archived.ID, Role: database.ChatMessageRoleAssistant})
	_, err = sqlDB.ExecContext(ctx, "UPDATE chats SET archived = true WHERE id = $1", archived.ID)
	require.NoError(t, err)
	_, err = fdb.InsertChatNestedCall(ctx, nestedCallParams(archived, archivedMsg, now))
	require.ErrorIs(t, err, sql.ErrNoRows, "an archived chat takes no new call")

	finished := nestedCallParams(chat, msg, now)
	finished.State = "denied"
	_, err = fdb.InsertChatNestedCall(ctx, finished)
	require.Error(t, err, "a terminal state needs finished_at")
}

// TestChatNestedCallFence proves an update from a stale fence changes
// nothing, and that a takeover moves the fence forward.
func TestChatNestedCallFence(t *testing.T) {
	t.Parallel()

	db, _, _ := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	now := dbtime.Now()
	chat := wakeupTestChat(t, db)
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	params := nestedCallParams(chat, msg, now)
	_, err := fdb.InsertChatNestedCall(ctx, params)
	require.NoError(t, err)

	newOwner := uuid.NullUUID{UUID: uuid.New(), Valid: true}
	takeover := forkdb.UpdateChatNestedCallParams{
		State:          "started",
		Associations:   json.RawMessage(`[]`),
		NewFence:       2,
		LeaseOwner:     newOwner,
		LeaseExpiresAt: sql.NullTime{Time: now.Add(time.Minute), Valid: true},
		LastSeq:        1,
		Now:            now,
		RequestID:      params.RequestID,
		ChatID:         chat.ID,
		Fence:          1,
	}
	call, err := fdb.UpdateChatNestedCall(ctx, takeover)
	require.NoError(t, err)
	require.Equal(t, int64(2), call.Fence)
	require.Equal(t, newOwner, call.LeaseOwner)

	digest := sha256.Sum256([]byte(`{"ok":true}`))
	stale := forkdb.UpdateChatNestedCallParams{
		State:        "completed",
		Associations: json.RawMessage(`[]`),
		Result:       pqtype.NullRawMessage{RawMessage: json.RawMessage(`{"ok":true}`), Valid: true},
		ResultDigest: digest[:],
		NewFence:     1,
		LastSeq:      2,
		FinishedAt:   sql.NullTime{Time: now, Valid: true},
		Now:          now,
		RequestID:    params.RequestID,
		ChatID:       chat.ID,
		Fence:        1,
	}
	_, err = fdb.UpdateChatNestedCall(ctx, stale)
	require.ErrorIs(t, err, sql.ErrNoRows, "the old owner lost the call")

	got, err := fdb.GetChatNestedCallForUpdate(ctx, forkdb.GetChatNestedCallForUpdateParams{RequestID: params.RequestID, ChatID: chat.ID})
	require.NoError(t, err)
	require.Equal(t, "started", got.State)
	require.False(t, got.Result.Valid)

	tooMany := takeover
	tooMany.Fence = 2
	tooMany.Associations = json.RawMessage(`[{},{},{},{},{},{},{},{},{},{},{},{},{},{},{},{},{}]`)
	_, err = fdb.UpdateChatNestedCall(ctx, tooMany)
	require.Error(t, err, "associations are bounded")
}

// TestChatNestedCallEvents proves events take the chat's next chat_seq,
// that a call's seq is unique, and that readers hide the calls and events of
// a deleted message until it is restored.
func TestChatNestedCallEvents(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	now := dbtime.Now()
	chat := wakeupTestChat(t, db)

	cursor, err := fdb.GetChatNestedCallCursor(ctx, chat.ID)
	require.NoError(t, err)
	require.Zero(t, cursor)

	first := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	second := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	a := nestedCallParams(chat, first, now)
	b := nestedCallParams(chat, second, now.Add(time.Second))
	b.Now = now.Add(time.Second)
	for _, p := range []forkdb.InsertChatNestedCallParams{a, b} {
		_, err := fdb.InsertChatNestedCall(ctx, p)
		require.NoError(t, err)
	}

	appendEvent := func(requestID uuid.UUID, seq int64, state string) forkdb.ChatNestedCallEvent {
		t.Helper()
		event, err := fdb.AppendChatNestedCallEvent(ctx, forkdb.AppendChatNestedCallEventParams{
			ChatID: chat.ID, RequestID: requestID, Seq: seq, State: state, Fence: 1, Now: now,
		})
		require.NoError(t, err)
		return event
	}
	require.Equal(t, int64(1), appendEvent(a.RequestID, 1, "started").ChatSeq)
	require.Equal(t, int64(2), appendEvent(b.RequestID, 1, "started").ChatSeq)
	require.Equal(t, int64(3), appendEvent(a.RequestID, 2, "delivery").ChatSeq)

	_, err = fdb.AppendChatNestedCallEvent(ctx, forkdb.AppendChatNestedCallEventParams{
		ChatID: chat.ID, RequestID: a.RequestID, Seq: 2, State: "completed", Fence: 1, Now: now,
	})
	require.Error(t, err, "a call's seq is unique")

	other := wakeupTestChat(t, db)
	_, err = fdb.AppendChatNestedCallEvent(ctx, forkdb.AppendChatNestedCallEventParams{
		ChatID: other.ID, RequestID: a.RequestID, Seq: 3, State: "delivery", Fence: 1, Now: now,
	})
	require.Error(t, err, "an event cannot name the call of another chat")

	cursor, err = fdb.GetChatNestedCallCursor(ctx, chat.ID)
	require.NoError(t, err)
	require.Equal(t, int64(3), cursor, "a failed append does not move the cursor")

	events, err := fdb.ListChatNestedCallEvents(ctx, forkdb.ListChatNestedCallEventsParams{ChatID: chat.ID, AfterSeq: 1, LimitCount: 10})
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Equal(t, []int64{2, 3}, []int64{events[0].ChatSeq, events[1].ChatSeq})

	calls, err := fdb.ListChatNestedCalls(ctx, forkdb.ListChatNestedCallsParams{ChatID: chat.ID, LimitCount: 10})
	require.NoError(t, err)
	require.Len(t, calls, 2)
	require.Equal(t, a.RequestID, calls[0].RequestID)

	// Edit and truncate mark the message deleted. Its calls leave the
	// snapshot and the stream, and come back when the message is restored.
	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_messages SET deleted = true WHERE id = $1", first.ID)
	require.NoError(t, err)
	calls, err = fdb.ListChatNestedCalls(ctx, forkdb.ListChatNestedCallsParams{ChatID: chat.ID, LimitCount: 10})
	require.NoError(t, err)
	require.Len(t, calls, 1)
	require.Equal(t, b.RequestID, calls[0].RequestID)
	events, err = fdb.ListChatNestedCallEvents(ctx, forkdb.ListChatNestedCallEventsParams{ChatID: chat.ID, AfterSeq: 0, LimitCount: 10})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, b.RequestID, events[0].RequestID)

	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_messages SET deleted = false WHERE id = $1", first.ID)
	require.NoError(t, err)
	calls, err = fdb.ListChatNestedCalls(ctx, forkdb.ListChatNestedCallsParams{ChatID: chat.ID, LimitCount: 10})
	require.NoError(t, err)
	require.Len(t, calls, 2)

	// Deleting the chat removes the journal with it.
	_, err = sqlDB.ExecContext(ctx, "DELETE FROM chats WHERE id = $1", chat.ID)
	require.NoError(t, err)
	var left int
	require.NoError(t, sqlDB.QueryRowContext(ctx,
		"SELECT (SELECT count(*) FROM chat_nested_calls WHERE chat_id = $1) + (SELECT count(*) FROM chat_nested_call_events WHERE chat_id = $1) + (SELECT count(*) FROM chat_nested_call_cursors WHERE chat_id = $1)",
		chat.ID).Scan(&left))
	require.Zero(t, left)
}

// TestChatNestedCallEventLockOrder proves an append outside a transaction
// waits for a transaction that holds the chat row lock and appends its own
// event, instead of taking the cursor row first and deadlocking with it.
func TestChatNestedCallEventLockOrder(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	now := dbtime.Now()
	chat := wakeupTestChat(t, db)
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	a := nestedCallParams(chat, msg, now)
	b := nestedCallParams(chat, msg, now)
	for _, p := range []forkdb.InsertChatNestedCallParams{a, b} {
		_, err := fdb.InsertChatNestedCall(ctx, p)
		require.NoError(t, err)
	}
	// The first event creates the cursor row, so both appends below take
	// the update path that locks it.
	_, err := fdb.AppendChatNestedCallEvent(ctx, forkdb.AppendChatNestedCallEventParams{
		ChatID: chat.ID, RequestID: a.RequestID, Seq: 1, State: "started", Fence: 1, Now: now,
	})
	require.NoError(t, err)

	var outside forkdb.ChatNestedCallEvent
	outsideDone := make(chan error, 1)
	var inside forkdb.ChatNestedCallEvent
	err = forkdb.InTx(db, func(tx database.Store, ftx forkdb.Store) error {
		if _, err := tx.GetChatByIDForUpdate(ctx, chat.ID); err != nil {
			return err
		}
		go func() {
			var err error
			outside, err = fdb.AppendChatNestedCallEvent(ctx, forkdb.AppendChatNestedCallEventParams{
				ChatID: chat.ID, RequestID: a.RequestID, Seq: 2, State: "completed", Fence: 1, Now: now,
			})
			outsideDone <- err
		}()
		testutil.Eventually(ctx, t, func(ctx context.Context) bool {
			var waiting int
			err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock'
					AND query LIKE '%name: AppendChatNestedCallEvent%'`).Scan(&waiting)
			return err == nil && waiting > 0
		}, testutil.IntervalFast, "the outside append waits for the chat row")
		var err error
		inside, err = ftx.AppendChatNestedCallEvent(ctx, forkdb.AppendChatNestedCallEventParams{
			ChatID: chat.ID, RequestID: b.RequestID, Seq: 1, State: "started", Fence: 1, Now: now,
		})
		return err
	}, nil)
	require.NoError(t, err)
	require.NoError(t, testutil.RequireReceive(ctx, t, outsideDone))
	require.Equal(t, int64(2), inside.ChatSeq, "the lock holder appends first")
	require.Equal(t, int64(3), outside.ChatSeq)
}

// TestChatNestedCallForUpdateLockOrder proves a journal write that starts
// with GetChatNestedCallForUpdate waits for a claim that holds the chat row
// instead of taking the call row first. The old query locked the call row
// first, so this pair of transactions deadlocked.
func TestChatNestedCallForUpdateLockOrder(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	now := dbtime.Now()
	chat := wakeupTestChat(t, db)
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	call := nestedCallParams(chat, msg, now)
	_, err := fdb.InsertChatNestedCall(ctx, call)
	require.NoError(t, err)
	key := forkdb.GetChatNestedCallForUpdateParams{RequestID: call.RequestID, ChatID: chat.ID}

	// The outside writer follows the finish path: lock the call, then
	// append its event, which locks the chat row and the cursor.
	outsideDone := make(chan error, 1)
	err = forkdb.InTx(db, func(tx database.Store, ftx forkdb.Store) error {
		if _, err := tx.GetChatByIDForUpdate(ctx, chat.ID); err != nil {
			return err
		}
		go func() {
			outsideDone <- forkdb.InTx(db, func(_ database.Store, otx forkdb.Store) error {
				if _, err := otx.GetChatNestedCallForUpdate(ctx, key); err != nil {
					return err
				}
				_, err := otx.AppendChatNestedCallEvent(ctx, forkdb.AppendChatNestedCallEventParams{
					ChatID: chat.ID, RequestID: call.RequestID, Seq: 1, State: "completed", Fence: 1, Now: now,
				})
				return err
			}, nil)
		}()
		testutil.Eventually(ctx, t, func(ctx context.Context) bool {
			var waiting int
			err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock'
					AND (query LIKE '%name: GetChatNestedCallForUpdate%'
						OR query LIKE '%name: AppendChatNestedCallEvent%')`).Scan(&waiting)
			return err == nil && waiting > 0
		}, testutil.IntervalFast, "the outside writer waits for the chat row")
		_, err := ftx.GetChatNestedCallForUpdate(ctx, key)
		return err
	}, nil)
	require.NoError(t, err, "the claim locks the call while it holds the chat")
	require.NoError(t, testutil.RequireReceive(ctx, t, outsideDone))

	// A missing call or a missing chat still returns no row.
	_, err = fdb.GetChatNestedCallForUpdate(ctx, forkdb.GetChatNestedCallForUpdateParams{RequestID: uuid.New(), ChatID: chat.ID})
	require.ErrorIs(t, err, sql.ErrNoRows)
	_, err = fdb.GetChatNestedCallForUpdate(ctx, forkdb.GetChatNestedCallForUpdateParams{RequestID: call.RequestID, ChatID: uuid.New()})
	require.ErrorIs(t, err, sql.ErrNoRows)
}

// TestChatNestedCallSweepAndPurge proves the lease sweep lists only open
// calls whose lease ran out, and the purge clears only the payloads of old
// finished calls while the binding and digests stay.
func TestChatNestedCallSweepAndPurge(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	now := dbtime.Now()
	chat := wakeupTestChat(t, db)
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})

	expired := nestedCallParams(chat, msg, now)
	expired.LeaseExpiresAt = sql.NullTime{Time: now.Add(-time.Second), Valid: true}
	live := nestedCallParams(chat, msg, now)
	oldDone := nestedCallParams(chat, msg, now)
	oldDone.State = "completed"
	oldDone.Result = pqtype.NullRawMessage{RawMessage: json.RawMessage(
		`{"status":"error","content":[{"type":"text","text":"sensitive"}],"error":{"code":"tool_failed","message":"sensitive"}}`), Valid: true}
	oldDone.LeaseExpiresAt = sql.NullTime{Time: now.Add(-time.Hour), Valid: true}
	oldDone.FinishedAt = sql.NullTime{Time: now.Add(-30 * 24 * time.Hour), Valid: true}
	newDone := nestedCallParams(chat, msg, now)
	newDone.State = "denied"
	newDone.FinishedAt = sql.NullTime{Time: now, Valid: true}
	for _, p := range []forkdb.InsertChatNestedCallParams{expired, live, oldDone, newDone} {
		_, err := fdb.InsertChatNestedCall(ctx, p)
		require.NoError(t, err)
	}
	for _, p := range []forkdb.InsertChatNestedCallParams{oldDone, newDone} {
		_, err := fdb.AppendChatNestedCallEvent(ctx, forkdb.AppendChatNestedCallEventParams{
			ChatID: chat.ID, RequestID: p.RequestID, Seq: 1, State: p.State, Fence: 1, Now: now,
			Error: pqtype.NullRawMessage{RawMessage: json.RawMessage(`{"code":"tool_failed","message":"sensitive"}`), Valid: true},
		})
		require.NoError(t, err)
	}

	lost, err := fdb.ListChatNestedCallsLeaseExpired(ctx, forkdb.ListChatNestedCallsLeaseExpiredParams{Now: now, LimitCount: 100})
	require.NoError(t, err)
	var lostIDs []uuid.UUID
	for _, c := range lost {
		if c.ChatID == chat.ID {
			lostIDs = append(lostIDs, c.RequestID)
		}
	}
	require.Equal(t, []uuid.UUID{expired.RequestID}, lostIDs)

	purged, err := fdb.PurgeChatNestedCallPayloads(ctx, forkdb.PurgeChatNestedCallPayloadsParams{Before: now.Add(-14 * 24 * time.Hour), LimitCount: 1000})
	require.NoError(t, err)
	require.EqualValues(t, 1, purged)
	got, err := fdb.GetChatNestedCall(ctx, forkdb.GetChatNestedCallParams{RequestID: oldDone.RequestID, ChatID: chat.ID})
	require.NoError(t, err)
	require.False(t, got.Input.Valid)
	require.True(t, got.Result.Valid)
	require.JSONEq(t, `{"status":"error","error":{"code":"tool_failed"}}`, string(got.Result.RawMessage),
		"the purge keeps only the outcome of the result")
	require.True(t, got.PayloadPurgedAt.Valid)
	require.Equal(t, oldDone.InputDigest, got.InputDigest)
	require.Equal(t, "completed", got.State)
	var eventError string
	require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT error::text FROM chat_nested_call_events WHERE request_id = $1", oldDone.RequestID).Scan(&eventError))
	require.JSONEq(t, `{"code":"tool_failed"}`, eventError, "the purge keeps only the code of an event error")
	require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT error::text FROM chat_nested_call_events WHERE request_id = $1", newDone.RequestID).Scan(&eventError))
	require.Contains(t, eventError, "sensitive", "a recent call keeps its event error")

	purged, err = fdb.PurgeChatNestedCallPayloads(ctx, forkdb.PurgeChatNestedCallPayloadsParams{Before: now.Add(-14 * 24 * time.Hour), LimitCount: 1000})
	require.NoError(t, err)
	require.Zero(t, purged, "a purged call is not purged again")

	var inputLeft bool
	require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT input IS NOT NULL FROM chat_nested_calls WHERE request_id = $1", newDone.RequestID).Scan(&inputLeft))
	require.True(t, inputLeft, "a recent call keeps its payload")
}

// TestChatNestedCallAdmission proves the admission writes paths and the
// exact effective input only under the fence of an open call, merges paths
// in their first order and keeps 64, and that the CHECKs refuse what the
// writer must never store.
func TestChatNestedCallAdmission(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	now := dbtime.Now()
	chat := wakeupTestChat(t, db)
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	params := nestedCallParams(chat, msg, now)
	_, err := fdb.InsertChatNestedCall(ctx, params)
	require.NoError(t, err)

	admit := func(fence int64, rewritten bool, input sql.NullString, inputBytes int32, paths ...string) (forkdb.RecordChatNestedCallAdmissionRow, error) {
		if paths == nil {
			paths = []string{}
		}
		return fdb.RecordChatNestedCallAdmission(ctx, forkdb.RecordChatNestedCallAdmissionParams{
			TouchedPaths: paths, RequestID: params.RequestID, ChatID: chat.ID, Fence: fence,
			Rewritten: rewritten, RewrittenBy: "pre_tool_use", Now: now,
			Input: input, InputBytes: inputBytes,
		})
	}
	read := func() (forkdb.ChatNestedCall, *forkdb.ChatNestedCallEffectiveInput) {
		t.Helper()
		call, err := fdb.GetChatNestedCall(ctx, forkdb.GetChatNestedCallParams{RequestID: params.RequestID, ChatID: chat.ID})
		require.NoError(t, err)
		input, err := fdb.GetChatNestedCallEffectiveInput(ctx, forkdb.GetChatNestedCallEffectiveInputParams{RequestID: params.RequestID, ChatID: chat.ID})
		if errors.Is(err, sql.ErrNoRows) {
			return call, nil
		}
		require.NoError(t, err)
		return call, &input
	}

	row, err := admit(1, false, sql.NullString{}, 0, "/a", "/b")
	require.NoError(t, err)
	require.EqualValues(t, 2, row.MergedPaths)
	call, input := read()
	require.Equal(t, []string{"/a", "/b"}, call.TouchedPaths)
	require.Empty(t, call.RewrittenBy)
	require.Nil(t, input, "a call no hook rewrote has no effective input")

	const exact = `{"path": "/c",   "z":1, "a":2}`
	row, err = admit(1, true, sql.NullString{String: exact, Valid: true}, int32(len(exact)), "/b", "/c")
	require.NoError(t, err)
	require.EqualValues(t, 3, row.MergedPaths)
	call, input = read()
	require.Equal(t, []string{"/a", "/b", "/c"}, call.TouchedPaths, "paths merge in their first order")
	require.Equal(t, "pre_tool_use", call.RewrittenBy)
	require.NotNil(t, input)
	require.Equal(t, exact, input.Input.String, "the stored input is the exact bytes")
	require.EqualValues(t, len(exact), input.InputBytes)

	_, err = admit(1, true, sql.NullString{}, forkdb.MaxChatNestedCallEffectiveInputBytes+1)
	require.NoError(t, err)
	call, input = read()
	require.NotNil(t, input)
	require.False(t, input.Input.Valid, "an oversized input stores no value")
	require.EqualValues(t, forkdb.MaxChatNestedCallEffectiveInputBytes+1, input.InputBytes)
	require.Equal(t, []string{"/a", "/b", "/c"}, call.TouchedPaths)

	_, err = admit(2, true, sql.NullString{String: `{}`, Valid: true}, 2, "/d")
	require.ErrorIs(t, err, sql.ErrNoRows, "a stale fence writes nothing")
	call, _ = read()
	require.Equal(t, []string{"/a", "/b", "/c"}, call.TouchedPaths)

	_, err = fdb.RecordChatNestedCallAdmission(ctx, forkdb.RecordChatNestedCallAdmissionParams{
		TouchedPaths: []string{""}, RequestID: params.RequestID, ChatID: chat.ID, Fence: 1, Now: now,
	})
	require.Error(t, err, "an empty path is refused")

	many := make([]string, 70)
	for i := range many {
		many[i] = fmt.Sprintf("/p%d", i)
	}
	row, err = admit(1, false, sql.NullString{}, 0, many...)
	require.NoError(t, err)
	require.EqualValues(t, 73, row.MergedPaths, "the count before the cut")
	call, _ = read()
	require.Len(t, call.TouchedPaths, 64)
	require.Equal(t, "/a", call.TouchedPaths[0])

	for name, bad := range map[string]struct {
		input sql.NullString
		bytes int32
	}{
		"not an object":       {sql.NullString{String: `[1]`, Valid: true}, 3},
		"not json":            {sql.NullString{String: `{"a":`, Valid: true}, 5},
		"wrong length":        {sql.NullString{String: `{}`, Valid: true}, 3},
		"absent and in range": {sql.NullString{}, 10},
	} {
		_, err := admit(1, true, bad.input, bad.bytes)
		require.Error(t, err, name)
	}

	cleared, err := fdb.ClearChatNestedCallRewrite(ctx, forkdb.ClearChatNestedCallRewriteParams{Now: now, RequestID: params.RequestID, ChatID: chat.ID, Fence: 2})
	require.NoError(t, err)
	require.Zero(t, cleared, "a stale fence clears nothing")
	cleared, err = fdb.ClearChatNestedCallRewrite(ctx, forkdb.ClearChatNestedCallRewriteParams{Now: now, RequestID: params.RequestID, ChatID: chat.ID, Fence: 1})
	require.NoError(t, err)
	require.EqualValues(t, 1, cleared)
	call, input = read()
	require.Empty(t, call.RewrittenBy)
	require.Nil(t, input)
	require.Len(t, call.TouchedPaths, 64, "clearing the rewrite keeps the paths")

	_, err = admit(1, true, sql.NullString{String: exact, Valid: true}, int32(len(exact)))
	require.NoError(t, err)
	digest := sha256.Sum256([]byte(`{"ok":true}`))
	_, err = fdb.UpdateChatNestedCall(ctx, forkdb.UpdateChatNestedCallParams{
		State: "completed", Associations: json.RawMessage(`[]`),
		Result:       pqtype.NullRawMessage{RawMessage: json.RawMessage(`{"status":"completed"}`), Valid: true},
		ResultDigest: digest[:], NewFence: 1, LastSeq: 2,
		FinishedAt: sql.NullTime{Time: now.Add(-30 * 24 * time.Hour), Valid: true},
		Now:        now, RequestID: params.RequestID, ChatID: chat.ID, Fence: 1,
	})
	require.NoError(t, err)
	_, err = admit(1, false, sql.NullString{}, 0, "/late")
	require.ErrorIs(t, err, sql.ErrNoRows, "a finished call takes no admission")
	cleared, err = fdb.ClearChatNestedCallRewrite(ctx, forkdb.ClearChatNestedCallRewriteParams{Now: now, RequestID: params.RequestID, ChatID: chat.ID, Fence: 1})
	require.NoError(t, err)
	require.Zero(t, cleared, "a finished call keeps its rewrite")

	_, err = fdb.PurgeChatNestedCallPayloads(ctx, forkdb.PurgeChatNestedCallPayloadsParams{Before: now.Add(-14 * 24 * time.Hour), LimitCount: 1000})
	require.NoError(t, err)
	call, input = read()
	require.Nil(t, input, "the purge removes the effective input")
	require.Equal(t, "pre_tool_use", call.RewrittenBy, "the purge keeps rewritten_by")
	require.Len(t, call.TouchedPaths, 64, "the purge keeps the paths")

	// Deleting the call removes its effective input with it.
	other := nestedCallParams(chat, msg, now)
	_, err = fdb.InsertChatNestedCall(ctx, other)
	require.NoError(t, err)
	_, err = fdb.RecordChatNestedCallAdmission(ctx, forkdb.RecordChatNestedCallAdmissionParams{
		TouchedPaths: []string{}, RequestID: other.RequestID, ChatID: chat.ID, Fence: 1, Now: now,
		Rewritten: true, RewrittenBy: "pre_tool_use", Input: sql.NullString{String: `{}`, Valid: true}, InputBytes: 2,
	})
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, "DELETE FROM chats WHERE id = $1", chat.ID)
	require.NoError(t, err)
	var left int
	require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM chat_nested_call_effective_inputs WHERE chat_id = $1", chat.ID).Scan(&left))
	require.Zero(t, left)
}

// TestChatNestedCallTouchedPaths proves the reader returns the recorded paths
// of exactly the bash calls it names, paired by position, in the order the
// calls started, and skips a call that recorded none.
func TestChatNestedCallTouchedPaths(t *testing.T) {
	t.Parallel()

	db, _, _ := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	now := dbtime.Now()
	chat := wakeupTestChat(t, db)
	first := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	second := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})

	call := func(chat database.Chat, msg database.ChatMessage, providerCallID string, at time.Time, paths ...string) {
		t.Helper()
		params := nestedCallParams(chat, msg, at)
		params.ProviderCallID = providerCallID
		_, err := fdb.InsertChatNestedCall(ctx, params)
		require.NoError(t, err)
		if paths == nil {
			return
		}
		_, err = fdb.RecordChatNestedCallAdmission(ctx, forkdb.RecordChatNestedCallAdmissionParams{
			TouchedPaths: paths, RequestID: params.RequestID, ChatID: chat.ID, Fence: 1, Now: at,
		})
		require.NoError(t, err)
	}
	call(chat, second, "call_b", now, "/w/b.go")
	call(chat, first, "call_a", now.Add(time.Second), "/w/a2.go")
	call(chat, first, "call_a", now, "/w/a1.go", "/w/shared.go")
	call(chat, first, "call_a", now.Add(2*time.Second))
	call(chat, first, "call_other", now, "/w/other.go")
	other := wakeupTestChat(t, db)
	otherMsg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: other.ID, Role: database.ChatMessageRoleAssistant})
	call(other, otherMsg, "call_a", now, "/w/foreign.go")

	list := func(chatID uuid.UUID, messageIDs []int64, callIDs []string) [][]string {
		t.Helper()
		got, err := fdb.ListChatNestedCallTouchedPaths(ctx, forkdb.ListChatNestedCallTouchedPathsParams{
			ChatID: chatID, AssistantMessageIds: messageIDs, ProviderCallIds: callIDs,
		})
		require.NoError(t, err)
		return got
	}
	require.Equal(t, [][]string{{"/w/a1.go", "/w/shared.go"}, {"/w/a2.go"}, {"/w/b.go"}},
		list(chat.ID, []int64{second.ID, first.ID}, []string{"call_b", "call_a"}))
	require.Empty(t, list(chat.ID, []int64{first.ID, second.ID}, []string{"call_b", "call_a"}), "the pairs are positional")
	require.Empty(t, list(other.ID, []int64{first.ID}, []string{"call_a"}), "another chat reads none")
	require.Equal(t, [][]string{{"/w/foreign.go"}}, list(other.ID, []int64{otherMsg.ID}, []string{"call_a"}))
	require.Empty(t, list(chat.ID, nil, nil))
}
