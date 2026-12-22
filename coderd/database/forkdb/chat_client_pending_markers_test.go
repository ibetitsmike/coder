package forkdb_test

import (
	"context"
	"database/sql"
	"testing"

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

func postClaimParams(pending forkdb.InsertChatClientPendingCallParams, id uuid.UUID) forkdb.ClaimChatClientPendingMarkerPostParams {
	return forkdb.ClaimChatClientPendingMarkerPostParams{
		PostClaimID:         id,
		ChatID:              pending.ChatID,
		AssistantMessageID:  pending.AssistantMessageID,
		ProviderCallID:      pending.ProviderCallID,
		OriginalInputDigest: pending.OriginalInputDigest,
	}
}

// markPendingCall inserts a pending row and its marker for a new assistant
// message of chat.
func markPendingCall(ctx context.Context, t *testing.T, db database.Store, fdb forkdb.Store, chat database.Chat) (database.ChatMessage, forkdb.InsertChatClientPendingCallParams) {
	t.Helper()
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	pending := pendingCallParams(chat, msg, `{"path":"/"}`)
	_, err := fdb.InsertChatClientPendingCall(ctx, pending)
	require.NoError(t, err)
	_, err = fdb.InsertChatClientPendingMarker(ctx, pendingMarkerParams(pending))
	require.NoError(t, err)
	return msg, pending
}

func postClaimOf(ctx context.Context, t *testing.T, sqlDB *sql.DB, chatID uuid.UUID, msgID int64) uuid.NullUUID {
	t.Helper()
	var id uuid.NullUUID
	require.NoError(t, sqlDB.QueryRowContext(ctx,
		"SELECT post_claim_id FROM chat_client_pending_markers WHERE chat_id = $1 AND assistant_message_id = $2",
		chatID, msgID).Scan(&id))
	return id
}

// waitForClaimLock waits until a claim waits on a row lock.
func waitForClaimLock(ctx context.Context, t *testing.T, sqlDB *sql.DB) {
	t.Helper()
	testutil.Eventually(ctx, t, func(ctx context.Context) bool {
		var waiting int
		err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
				AND query LIKE '%name: ClaimChatClientPendingMarkerPost%'`).Scan(&waiting)
		return err == nil && waiting > 0
	}, testutil.IntervalFast, "the claim waits for a row lock")
}

// TestChatClientPendingMarkerPostClaim proves the claim is write once, needs
// the pending row and a live assistant message that match the marker, and
// leaves the chat and message versions as they are.
func TestChatClientPendingMarkerPostClaim(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := wakeupTestChat(t, db)
	msg, pending := markPendingCall(ctx, t, db, fdb, chat)
	get := forkdb.GetChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: msg.ID}

	versions := func() (history, snapshot, revision int64) {
		t.Helper()
		require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT history_version, snapshot_version FROM chats WHERE id = $1", chat.ID).Scan(&history, &snapshot))
		require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT revision FROM chat_messages WHERE id = $1", msg.ID).Scan(&revision))
		return history, snapshot, revision
	}
	historyBefore, snapshotBefore, revisionBefore := versions()

	unclaimed, err := fdb.GetChatClientPendingMarker(ctx, get)
	require.NoError(t, err)
	require.False(t, unclaimed.PostClaimID.Valid, "a new marker has no claim")

	// The nil UUID fails the column check.
	_, err = fdb.ClaimChatClientPendingMarkerPost(ctx, postClaimParams(pending, uuid.Nil))
	require.ErrorContains(t, err, "chat_client_pending_markers_post_claim_id_check")

	// A claim must match the marker and its pending row.
	other := wakeupTestChat(t, db)
	bare := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	mismatches := map[string]func(p *forkdb.ClaimChatClientPendingMarkerPostParams){
		"provider call id": func(p *forkdb.ClaimChatClientPendingMarkerPostParams) { p.ProviderCallID = "call_2" },
		"digest":           func(p *forkdb.ClaimChatClientPendingMarkerPostParams) { p.OriginalInputDigest = make([]byte, 32) },
		"chat":             func(p *forkdb.ClaimChatClientPendingMarkerPostParams) { p.ChatID = other.ID },
		"message":          func(p *forkdb.ClaimChatClientPendingMarkerPostParams) { p.AssistantMessageID = bare.ID },
	}
	for name, mutate := range mismatches {
		mismatch := postClaimParams(pending, uuid.New())
		mutate(&mismatch)
		_, err = fdb.ClaimChatClientPendingMarkerPost(ctx, mismatch)
		require.ErrorIs(t, err, sql.ErrNoRows, "a mismatched %s claims nothing", name)
	}
	require.False(t, postClaimOf(ctx, t, sqlDB, chat.ID, msg.ID).Valid, "the failed claims left no claim")

	first := uuid.New()
	claimed, err := fdb.ClaimChatClientPendingMarkerPost(ctx, postClaimParams(pending, first))
	require.NoError(t, err)
	require.Equal(t, uuid.NullUUID{UUID: first, Valid: true}, claimed.PostClaimID)
	require.Equal(t, unclaimed.CreatedAt, claimed.CreatedAt)
	require.Equal(t, unclaimed.OriginalInputDigest, claimed.OriginalInputDigest)
	got, err := fdb.GetChatClientPendingMarker(ctx, get)
	require.NoError(t, err)
	require.Equal(t, claimed, got, "the lookup returns the claim")

	historyAfter, snapshotAfter, revisionAfter := versions()
	require.Equal(t, historyBefore, historyAfter, "history_version")
	require.Equal(t, snapshotBefore, snapshotAfter, "snapshot_version")
	require.Equal(t, revisionBefore, revisionAfter, "message revision")

	// A second claim has no winner and the first claim holds, with the same
	// id too.
	_, err = fdb.ClaimChatClientPendingMarkerPost(ctx, postClaimParams(pending, uuid.New()))
	require.ErrorIs(t, err, sql.ErrNoRows, "a second claim")
	_, err = fdb.ClaimChatClientPendingMarkerPost(ctx, postClaimParams(pending, first))
	require.ErrorIs(t, err, sql.ErrNoRows, "a repeat of the first claim")
	require.Equal(t, uuid.NullUUID{UUID: first, Valid: true}, postClaimOf(ctx, t, sqlDB, chat.ID, msg.ID))

	// The pending payload is still there and unchanged.
	call, err := fdb.GetChatClientPendingCall(ctx, forkdb.GetChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: msg.ID})
	require.NoError(t, err)
	require.Equal(t, pending.Args, call.Args)

	// Without its pending row a marker cannot be claimed.
	orphanMsg, orphan := markPendingCall(ctx, t, db, fdb, chat)
	_, err = fdb.DeleteChatClientPendingCall(ctx, forkdb.DeleteChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: orphanMsg.ID, ProviderCallID: orphan.ProviderCallID})
	require.NoError(t, err)
	_, err = fdb.ClaimChatClientPendingMarkerPost(ctx, postClaimParams(orphan, uuid.New()))
	require.ErrorIs(t, err, sql.ErrNoRows, "a deleted pending row")
	require.False(t, postClaimOf(ctx, t, sqlDB, chat.ID, orphanMsg.ID).Valid, "the marker stays unclaimed")

	// The pending row must name the claimed digest too. Replace the row
	// with one of another digest under the same call id.
	replacedMsg, replaced := markPendingCall(ctx, t, db, fdb, chat)
	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_client_pending_calls SET original_input_digest = $1 WHERE assistant_message_id = $2", make([]byte, 32), replacedMsg.ID)
	require.NoError(t, err)
	_, err = fdb.ClaimChatClientPendingMarkerPost(ctx, postClaimParams(replaced, uuid.New()))
	require.ErrorIs(t, err, sql.ErrNoRows, "a pending row of another digest")

	// A soft deleted message cannot be claimed.
	deletedMsg, deleted := markPendingCall(ctx, t, db, fdb, chat)
	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_messages SET deleted = true WHERE id = $1", deletedMsg.ID)
	require.NoError(t, err)
	_, err = fdb.ClaimChatClientPendingMarkerPost(ctx, postClaimParams(deleted, uuid.New()))
	require.ErrorIs(t, err, sql.ErrNoRows, "a deleted message")
	require.False(t, postClaimOf(ctx, t, sqlDB, chat.ID, deletedMsg.ID).Valid)

	// Both deletes remove a claimed marker.
	n, err := fdb.DeleteChatClientPendingMarker(ctx, forkdb.DeleteChatClientPendingMarkerParams{ChatID: chat.ID, AssistantMessageID: msg.ID, ProviderCallID: pending.ProviderCallID})
	require.NoError(t, err)
	require.EqualValues(t, 1, n, "the scoped delete removes a claimed marker")
	_, err = fdb.GetChatClientPendingMarker(ctx, get)
	require.ErrorIs(t, err, sql.ErrNoRows)

	chatWide := wakeupTestChat(t, db)
	wideMsg, wide := markPendingCall(ctx, t, db, fdb, chatWide)
	_, err = fdb.ClaimChatClientPendingMarkerPost(ctx, postClaimParams(wide, uuid.New()))
	require.NoError(t, err)
	markPendingCall(ctx, t, db, fdb, chatWide)
	n, err = fdb.DeleteChatClientPendingMarkers(ctx, chatWide.ID)
	require.NoError(t, err)
	require.EqualValues(t, 2, n, "the chat-wide delete removes claimed and unclaimed markers")
	_, err = fdb.GetChatClientPendingMarker(ctx, forkdb.GetChatClientPendingMarkerParams{ChatID: chatWide.ID, AssistantMessageID: wideMsg.ID})
	require.ErrorIs(t, err, sql.ErrNoRows)
}

// TestChatClientPendingMarkerPostClaimRollback proves a claim that rolls back
// leaves the marker unclaimed, so a later claim wins.
func TestChatClientPendingMarkerPostClaimRollback(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := wakeupTestChat(t, db)
	msg, pending := markPendingCall(ctx, t, db, fdb, chat)

	errRollback := xerrors.New("roll back")
	err := forkdb.InTx(db, func(_ database.Store, ftx forkdb.Store) error {
		claimed, err := ftx.ClaimChatClientPendingMarkerPost(ctx, postClaimParams(pending, uuid.New()))
		require.NoError(t, err)
		require.True(t, claimed.PostClaimID.Valid)
		return errRollback
	}, nil)
	require.ErrorIs(t, err, errRollback)
	require.False(t, postClaimOf(ctx, t, sqlDB, chat.ID, msg.ID).Valid, "the rolled back claim left no claim")

	winner := uuid.New()
	claimed, err := fdb.ClaimChatClientPendingMarkerPost(ctx, postClaimParams(pending, winner))
	require.NoError(t, err)
	require.Equal(t, winner, claimed.PostClaimID.UUID)
}

// TestChatClientPendingMarkerPostClaimContention proves concurrent claims of
// one marker have exactly one winner.
func TestChatClientPendingMarkerPostClaimContention(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := wakeupTestChat(t, db)
	msg, pending := markPendingCall(ctx, t, db, fdb, chat)

	const claimers = 8
	type result struct {
		id  uuid.UUID
		err error
	}
	start := make(chan struct{})
	results := make(chan result, claimers)
	for range claimers {
		go func() {
			id := uuid.New()
			<-start
			_, err := fdb.ClaimChatClientPendingMarkerPost(ctx, postClaimParams(pending, id))
			results <- result{id, err}
		}()
	}
	close(start)

	var winners []uuid.UUID
	for range claimers {
		res := testutil.RequireReceive(ctx, t, results)
		if res.err == nil {
			winners = append(winners, res.id)
			continue
		}
		require.ErrorIs(t, res.err, sql.ErrNoRows, "a losing claim has no winner")
	}
	require.Len(t, winners, 1, "exactly one claim wins")
	require.Equal(t, uuid.NullUUID{UUID: winners[0], Valid: true}, postClaimOf(ctx, t, sqlDB, chat.ID, msg.ID))
}

// TestChatClientPendingMarkerPostClaimWaits proves a claim waits for a claim
// or a pending delete that holds the rows, and reads their outcome.
func TestChatClientPendingMarkerPostClaimWaits(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)

	type result struct {
		row forkdb.ChatClientPendingMarker
		err error
	}
	claimAsync := func(params forkdb.ClaimChatClientPendingMarkerPostParams) <-chan result {
		ch := make(chan result, 1)
		go func() {
			row, err := fdb.ClaimChatClientPendingMarkerPost(ctx, params)
			ch <- result{row, err}
		}()
		return ch
	}

	for _, commit := range []bool{false, true} {
		chat := wakeupTestChat(t, db)
		msg, pending := markPendingCall(ctx, t, db, fdb, chat)

		holder, err := sqlDB.BeginTx(ctx, nil)
		require.NoError(t, err)
		first := uuid.New()
		_, err = forkdb.New(holder).ClaimChatClientPendingMarkerPost(ctx, postClaimParams(pending, first))
		require.NoError(t, err)

		second := uuid.New()
		waiting := claimAsync(postClaimParams(pending, second))
		waitForClaimLock(ctx, t, sqlDB)

		if commit {
			require.NoError(t, holder.Commit())
			res := testutil.RequireReceive(ctx, t, waiting)
			require.ErrorIs(t, res.err, sql.ErrNoRows, "the waiting claim loses to a committed claim")
			require.Equal(t, first, postClaimOf(ctx, t, sqlDB, chat.ID, msg.ID).UUID)
			continue
		}
		require.NoError(t, holder.Rollback())
		res := testutil.RequireReceive(ctx, t, waiting)
		require.NoError(t, res.err, "the waiting claim wins after a rollback")
		require.Equal(t, second, res.row.PostClaimID.UUID)
		require.Equal(t, second, postClaimOf(ctx, t, sqlDB, chat.ID, msg.ID).UUID)
	}

	// A claim waits for an uncommitted delete of the pending row and claims
	// nothing once it commits.
	chat := wakeupTestChat(t, db)
	msg, pending := markPendingCall(ctx, t, db, fdb, chat)
	deleter, err := sqlDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = forkdb.New(deleter).DeleteChatClientPendingCall(ctx, forkdb.DeleteChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: msg.ID, ProviderCallID: pending.ProviderCallID})
	require.NoError(t, err)
	waiting := claimAsync(postClaimParams(pending, uuid.New()))
	waitForClaimLock(ctx, t, sqlDB)
	require.NoError(t, deleter.Commit())
	res := testutil.RequireReceive(ctx, t, waiting)
	require.ErrorIs(t, res.err, sql.ErrNoRows, "the claim loses to a committed delete")
	require.False(t, postClaimOf(ctx, t, sqlDB, chat.ID, msg.ID).Valid)

	// A delete of the pending row waits for a claim that holds it.
	chat = wakeupTestChat(t, db)
	msg, pending = markPendingCall(ctx, t, db, fdb, chat)
	claimer, err := sqlDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = forkdb.New(claimer).ClaimChatClientPendingMarkerPost(ctx, postClaimParams(pending, uuid.New()))
	require.NoError(t, err)
	probe, err := sqlDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = probe.ExecContext(ctx, "SELECT 1 FROM chat_client_pending_calls WHERE assistant_message_id = $1 FOR UPDATE NOWAIT", msg.ID)
	require.Error(t, err, "the claim holds the pending row")
	require.NoError(t, probe.Rollback())
	require.NoError(t, claimer.Commit())
}
