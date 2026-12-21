package forkdb_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

func pendingMarkerParams(pending forkdb.InsertChatClientPendingCallParams) forkdb.InsertChatClientPendingMarkerParams {
	return forkdb.InsertChatClientPendingMarkerParams{
		ChatID:              pending.ChatID,
		AssistantMessageID:  pending.AssistantMessageID,
		ProviderCallID:      pending.ProviderCallID,
		OriginalInputDigest: pending.OriginalInputDigest,
		Now:                 dbtime.Now(),
	}
}

// TestChatClientPendingMarkerInsert proves the insert needs a pending row of
// a live assistant message of the chat with the same provider call and
// digest, never overwrites a marker, and leaves the chat and message versions
// as they are.
func TestChatClientPendingMarkerInsert(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := wakeupTestChat(t, db)

	// No pending row, no marker.
	bare := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	_, err := fdb.InsertChatClientPendingMarker(ctx, pendingMarkerParams(pendingCallParams(chat, bare, `{}`)))
	require.ErrorIs(t, err, sql.ErrNoRows, "a message without a pending row")

	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	pending := pendingCallParams(chat, msg, `{"path":"/"}`)
	_, err = fdb.InsertChatClientPendingCall(ctx, pending)
	require.NoError(t, err)

	versions := func() (history, snapshot, revision int64) {
		t.Helper()
		require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT history_version, snapshot_version FROM chats WHERE id = $1", chat.ID).Scan(&history, &snapshot))
		require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT revision FROM chat_messages WHERE id = $1", msg.ID).Scan(&revision))
		return history, snapshot, revision
	}
	historyBefore, snapshotBefore, revisionBefore := versions()

	// A marker must match the pending row it marks.
	params := pendingMarkerParams(pending)
	other := wakeupTestChat(t, db)
	mismatches := map[string]func(p *forkdb.InsertChatClientPendingMarkerParams){
		"provider call id": func(p *forkdb.InsertChatClientPendingMarkerParams) { p.ProviderCallID = "call_2" },
		"digest":           func(p *forkdb.InsertChatClientPendingMarkerParams) { p.OriginalInputDigest = make([]byte, 32) },
		"chat":             func(p *forkdb.InsertChatClientPendingMarkerParams) { p.ChatID = other.ID },
		"message":          func(p *forkdb.InsertChatClientPendingMarkerParams) { p.AssistantMessageID = bare.ID },
	}
	for name, mutate := range mismatches {
		mismatch := params
		mutate(&mismatch)
		_, err = fdb.InsertChatClientPendingMarker(ctx, mismatch)
		require.ErrorIs(t, err, sql.ErrNoRows, "a mismatched %s inserts nothing", name)
	}

	marker, err := fdb.InsertChatClientPendingMarker(ctx, params)
	require.NoError(t, err)
	require.Equal(t, chat.ID, marker.ChatID)
	require.Equal(t, msg.ID, marker.AssistantMessageID)
	require.Equal(t, pending.ProviderCallID, marker.ProviderCallID)
	require.Equal(t, pending.OriginalInputDigest, marker.OriginalInputDigest)
	got, err := fdb.GetChatClientPendingMarker(ctx, forkdb.GetChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: msg.ID})
	require.NoError(t, err)
	require.Equal(t, marker, got)

	historyAfter, snapshotAfter, revisionAfter := versions()
	require.Equal(t, historyBefore, historyAfter, "history_version")
	require.Equal(t, snapshotBefore, snapshotAfter, "snapshot_version")
	require.Equal(t, revisionBefore, revisionAfter, "message revision")

	// A retry returns no row and the first marker holds.
	_, err = fdb.InsertChatClientPendingMarker(ctx, params)
	require.ErrorIs(t, err, sql.ErrNoRows, "a retry inserts nothing")

	// A new pending call of the same message cannot replace the marker.
	_, err = fdb.DeleteChatClientPendingCall(ctx, forkdb.DeleteChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: msg.ID, ProviderCallID: pending.ProviderCallID})
	require.NoError(t, err)
	second := pending
	second.ProviderCallID = "call_2"
	_, err = fdb.InsertChatClientPendingCall(ctx, second)
	require.NoError(t, err)
	_, err = fdb.InsertChatClientPendingMarker(ctx, pendingMarkerParams(second))
	require.ErrorIs(t, err, sql.ErrNoRows, "a second marker of the message inserts nothing")
	got, err = fdb.GetChatClientPendingMarker(ctx, forkdb.GetChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: msg.ID})
	require.NoError(t, err)
	require.Equal(t, marker, got, "the first marker holds")

	// The pending row must belong to a live assistant message. The pending
	// insert refuses a user message, so write that row directly.
	user := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleUser})
	userPending := pendingCallParams(chat, user, `{}`)
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO chat_client_pending_calls
		(chat_id, assistant_message_id, provider_call_id, tool_name, args, original_input_digest)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		chat.ID, user.ID, userPending.ProviderCallID, userPending.ToolName, userPending.Args, userPending.OriginalInputDigest)
	require.NoError(t, err)
	_, err = fdb.InsertChatClientPendingMarker(ctx, pendingMarkerParams(userPending))
	require.ErrorIs(t, err, sql.ErrNoRows, "a user message")

	deleted := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	deletedPending := pendingCallParams(chat, deleted, `{}`)
	_, err = fdb.InsertChatClientPendingCall(ctx, deletedPending)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_messages SET deleted = true WHERE id = $1", deleted.ID)
	require.NoError(t, err)
	_, err = fdb.InsertChatClientPendingMarker(ctx, pendingMarkerParams(deletedPending))
	require.ErrorIs(t, err, sql.ErrNoRows, "a deleted message")
}

// TestChatClientPendingMarkerLifecycle proves the marker outlives its pending
// row, a deleted message hides the marker from reads but not from cleanup,
// and deleting the message or the chat removes the marker.
func TestChatClientPendingMarkerLifecycle(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := wakeupTestChat(t, db)
	count := func(chatID any) (n int) {
		t.Helper()
		require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM chat_client_pending_markers WHERE chat_id = $1", chatID).Scan(&n))
		return n
	}
	mark := func() database.ChatMessage {
		t.Helper()
		msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
		pending := pendingCallParams(chat, msg, `{}`)
		_, err := fdb.InsertChatClientPendingCall(ctx, pending)
		require.NoError(t, err)
		_, err = fdb.InsertChatClientPendingMarker(ctx, pendingMarkerParams(pending))
		require.NoError(t, err)
		return msg
	}

	// The marker survives the removal of its pending row.
	orphan := mark()
	n, err := fdb.DeleteChatClientPendingCalls(ctx, chat.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	_, err = fdb.GetChatClientPendingCall(ctx, forkdb.GetChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: orphan.ID})
	require.ErrorIs(t, err, sql.ErrNoRows)
	got, err := fdb.GetChatClientPendingMarker(ctx, forkdb.GetChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: orphan.ID})
	require.NoError(t, err, "the marker outlives the pending row")
	require.Equal(t, "call_1", got.ProviderCallID)

	// The scoped delete names the provider call.
	n, err = fdb.DeleteChatClientPendingMarker(ctx, forkdb.DeleteChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: orphan.ID, ProviderCallID: "call_2"})
	require.NoError(t, err)
	require.EqualValues(t, 0, n, "another provider call removes nothing")
	n, err = fdb.DeleteChatClientPendingMarker(ctx, forkdb.DeleteChatClientPendingMarkerParams{ChatID: wakeupTestChat(t, db).ID, AssistantMessageID: orphan.ID, ProviderCallID: "call_1"})
	require.NoError(t, err)
	require.EqualValues(t, 0, n, "another chat removes nothing")
	n, err = fdb.DeleteChatClientPendingMarker(ctx, forkdb.DeleteChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: orphan.ID, ProviderCallID: "call_1"})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)

	// A soft delete hides the marker, and Delete still removes it.
	edited := mark()
	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_messages SET deleted = true WHERE id = $1", edited.ID)
	require.NoError(t, err)
	_, err = fdb.GetChatClientPendingMarker(ctx, forkdb.GetChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: edited.ID})
	require.ErrorIs(t, err, sql.ErrNoRows, "the marker of a deleted message is hidden")
	n, err = fdb.DeleteChatClientPendingMarker(ctx, forkdb.DeleteChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: edited.ID, ProviderCallID: "call_1"})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	n, err = fdb.DeleteChatClientPendingMarker(ctx, forkdb.DeleteChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: edited.ID, ProviderCallID: "call_1"})
	require.NoError(t, err)
	require.EqualValues(t, 0, n, "a second delete removes nothing")

	// Deleting the message removes its marker.
	removed := mark()
	_, err = sqlDB.ExecContext(ctx, "DELETE FROM chat_messages WHERE id = $1", removed.ID)
	require.NoError(t, err)
	require.Zero(t, count(chat.ID), "deleting the message removes its marker")

	// Deleting the chat removes its markers.
	mark()
	require.Equal(t, 1, count(chat.ID))
	_, err = sqlDB.ExecContext(ctx, "DELETE FROM chats WHERE id = $1", chat.ID)
	require.NoError(t, err)
	require.Zero(t, count(chat.ID), "deleting the chat removes its markers")
}

// TestDeleteChatClientPendingMarkers proves the chat-wide delete removes every
// marker of the chat, the marker of a deleted message too, and keeps the
// markers of other chats.
func TestDeleteChatClientPendingMarkers(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := wakeupTestChat(t, db)
	other := wakeupTestChat(t, db)
	count := func(chatID any) (n int) {
		t.Helper()
		require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM chat_client_pending_markers WHERE chat_id = $1", chatID).Scan(&n))
		return n
	}
	mark := func(c database.Chat) database.ChatMessage {
		t.Helper()
		msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: c.ID, Role: database.ChatMessageRoleAssistant})
		pending := pendingCallParams(c, msg, `{}`)
		_, err := fdb.InsertChatClientPendingCall(ctx, pending)
		require.NoError(t, err)
		_, err = fdb.InsertChatClientPendingMarker(ctx, pendingMarkerParams(pending))
		require.NoError(t, err)
		return msg
	}

	mark(chat)
	deleted := mark(chat)
	_, err := sqlDB.ExecContext(ctx, "UPDATE chat_messages SET deleted = true WHERE id = $1", deleted.ID)
	require.NoError(t, err)
	mark(other)

	n, err := fdb.DeleteChatClientPendingMarkers(ctx, chat.ID)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	require.Zero(t, count(chat.ID))
	require.Equal(t, 1, count(other.ID), "the markers of another chat stay")

	n, err = fdb.DeleteChatClientPendingMarkers(ctx, chat.ID)
	require.NoError(t, err)
	require.EqualValues(t, 0, n, "a second delete removes nothing")
}
