package forkdb_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

type stagedQueueFixture struct {
	ctx   context.Context
	db    database.Store
	fdb   forkdb.Store
	sqlDB *sql.DB
	chat  database.Chat
}

func newStagedQueueFixture(t *testing.T) stagedQueueFixture {
	t.Helper()
	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	return stagedQueueFixture{
		ctx:   testutil.Context(t, testutil.WaitLong),
		db:    db,
		fdb:   mustFrom(t, db),
		sqlDB: sqlDB,
		chat:  wakeupTestChat(t, db),
	}
}

// stage uploads a small file to the chat and finishes it.
func (f stagedQueueFixture) stage(t *testing.T) forkdb.ChatStagedFile {
	t.Helper()
	data := []byte{0x00, 0xff, 0x80, 0x0a}
	file, err := f.fdb.InsertChatStagedFile(f.ctx, forkdb.InsertChatStagedFileParams{
		ID: uuid.New(), Name: "blob.bin", MediaType: "application/octet-stream",
		SizeBytes: int64(len(data)), RetentionSeconds: 3600, ChatID: f.chat.ID,
	})
	require.NoError(t, err)
	n, err := f.fdb.InsertChatStagedFileChunk(f.ctx, forkdb.InsertChatStagedFileChunkParams{
		Data: data, StagedFileID: file.ID, ChatID: f.chat.ID,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	sum := sha256.Sum256(data)
	file, err = f.fdb.FinishChatStagedFileUpload(f.ctx, forkdb.FinishChatStagedFileUploadParams{
		Sha256: sum[:], ID: file.ID, ChatID: f.chat.ID,
	})
	require.NoError(t, err)
	return file
}

func (f stagedQueueFixture) get(t *testing.T, id uuid.UUID) forkdb.ChatStagedFile {
	t.Helper()
	file, err := f.fdb.GetChatStagedFile(f.ctx, forkdb.GetChatStagedFileParams{ID: id, ChatID: f.chat.ID})
	require.NoError(t, err)
	return file
}

func (f stagedQueueFixture) requireGone(t *testing.T, id uuid.UUID) {
	t.Helper()
	_, err := f.fdb.GetChatStagedFile(f.ctx, forkdb.GetChatStagedFileParams{ID: id, ChatID: f.chat.ID})
	require.ErrorIs(t, err, sql.ErrNoRows, "the file is deleted")
	var chunks int
	require.NoError(t, f.sqlDB.QueryRowContext(f.ctx, `SELECT count(*) FROM chat_staged_file_chunks WHERE staged_file_id = $1`, id).Scan(&chunks))
	require.Zero(t, chunks, "the bytes go with the file")
}

func (f stagedQueueFixture) workspace(t *testing.T) uuid.UUID {
	t.Helper()
	tv := dbgen.TemplateVersion(t, f.db, database.TemplateVersion{
		OrganizationID: f.chat.OrganizationID,
		CreatedBy:      f.chat.OwnerID,
	})
	tmpl := dbgen.Template(t, f.db, database.Template{
		OrganizationID:  f.chat.OrganizationID,
		ActiveVersionID: tv.ID,
		CreatedBy:       f.chat.OwnerID,
	})
	return dbgen.Workspace(t, f.db, database.WorkspaceTable{
		OwnerID:        f.chat.OwnerID,
		OrganizationID: f.chat.OrganizationID,
		TemplateID:     tmpl.ID,
	}).ID
}

func (f stagedQueueFixture) bind(t *testing.T, workspaceID uuid.NullUUID) {
	t.Helper()
	_, err := f.db.UpdateChatWorkspaceBinding(f.ctx, database.UpdateChatWorkspaceBindingParams{
		ID: f.chat.ID, WorkspaceID: workspaceID,
	})
	require.NoError(t, err)
}

func (f stagedQueueFixture) enqueue(t *testing.T) database.ChatQueuedMessage {
	t.Helper()
	q, err := f.db.InsertChatQueuedMessageWithCreator(f.ctx, database.InsertChatQueuedMessageWithCreatorParams{
		ChatID:       f.chat.ID,
		Content:      json.RawMessage(`[]`),
		CreatedBy:    f.chat.OwnerID,
		BusyBehavior: database.ChatBusyBehaviorQueue,
	})
	require.NoError(t, err)
	return q
}

func (f stagedQueueFixture) queue(t *testing.T, queuedID int64, ids ...uuid.UUID) []uuid.UUID {
	t.Helper()
	got, err := f.fdb.QueueChatStagedFiles(f.ctx, forkdb.QueueChatStagedFilesParams{
		QueuedMessageID: queuedID, ChatID: f.chat.ID, Ids: ids,
	})
	require.NoError(t, err)
	return got
}

func (f stagedQueueFixture) submit(t *testing.T, messageID int64, ids ...uuid.UUID) []uuid.UUID {
	t.Helper()
	got, err := f.fdb.SubmitChatStagedFiles(f.ctx, forkdb.SubmitChatStagedFilesParams{
		MessageID: messageID, ChatID: f.chat.ID, Ids: ids,
	})
	require.NoError(t, err)
	return got
}

func (f stagedQueueFixture) promote(t *testing.T, queuedID, messageID int64) []uuid.UUID {
	t.Helper()
	got, err := f.fdb.PromoteQueuedChatStagedFiles(f.ctx, forkdb.PromoteQueuedChatStagedFilesParams{
		MessageID: messageID, ChatID: f.chat.ID, QueuedMessageID: queuedID,
	})
	require.NoError(t, err)
	return got
}

func (f stagedQueueFixture) message(t *testing.T) int64 {
	t.Helper()
	return dbgen.ChatMessage(t, f.db, database.ChatMessage{ChatID: f.chat.ID}).ID
}

func (f stagedQueueFixture) claim(t *testing.T) (forkdb.ChatStagedFile, error) {
	t.Helper()
	return f.fdb.ClaimChatStagedFile(f.ctx, forkdb.ClaimChatStagedFileParams{
		AttemptID: uuid.New(), LeaseSeconds: 60, ChatID: f.chat.ID,
	})
}

func TestChatStagedFileQueueRelease(t *testing.T) {
	t.Parallel()

	f := newStagedQueueFixture(t)
	ws := f.workspace(t)
	f.bind(t, uuid.NullUUID{UUID: ws, Valid: true})

	a, b, c := f.stage(t), f.stage(t), f.stage(t)
	q1, q2 := f.enqueue(t), f.enqueue(t)
	require.ElementsMatch(t, []uuid.UUID{a.ID, b.ID}, f.queue(t, q1.ID, a.ID, b.ID))
	require.Equal(t, []uuid.UUID{c.ID}, f.queue(t, q2.ID, c.ID))
	got := f.get(t, a.ID)
	require.Equal(t, "queued", got.State)
	require.Equal(t, q1.ID, got.QueuedMessageID.Int64)
	require.Equal(t, ws, got.TargetWorkspaceID.UUID, "queue acceptance pins the binding")
	require.False(t, got.MessageID.Valid, "a queued file has no history message")

	require.Equal(t, []uuid.UUID{a.ID}, f.queue(t, q1.ID, a.ID), "the same queued message replays")
	require.Empty(t, f.queue(t, q2.ID, a.ID), "another queued message cannot take a queued file")
	require.Empty(t, f.submit(t, f.message(t), a.ID), "a history message cannot take a queued file")

	// A queue edit keeps a and deletes b. The other queued message keeps c.
	n, err := f.fdb.DeleteChatStagedFilesRemovedFromQueuedMessage(f.ctx, forkdb.DeleteChatStagedFilesRemovedFromQueuedMessageParams{
		ChatID: f.chat.ID, QueuedMessageID: q1.ID, KeepIds: []uuid.UUID{a.ID},
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.Equal(t, "queued", f.get(t, a.ID).State)
	require.Equal(t, ws, f.get(t, a.ID).TargetWorkspaceID.UUID, "a kept file keeps its pin")
	f.requireGone(t, b.ID)
	require.Equal(t, q2.ID, f.get(t, c.ID).QueuedMessageID.Int64, "another queued message keeps its files")

	// Discarding a queued message gives its files back.
	n, err = f.db.DeleteChatQueuedMessageReturningCount(f.ctx, database.DeleteChatQueuedMessageReturningCountParams{
		ID: q1.ID, ChatID: f.chat.ID,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	got = f.get(t, a.ID)
	require.Equal(t, "staged", got.State)
	require.False(t, got.QueuedMessageID.Valid)
	require.False(t, got.TargetWorkspaceID.Valid)
	require.Equal(t, "queued", f.get(t, c.ID).State, "another queued message keeps its files")

	// Clearing the queue gives back the rest.
	_, err = f.db.DeleteAllChatQueuedMessagesReturningCount(f.ctx, f.chat.ID)
	require.NoError(t, err)
	require.Equal(t, "staged", f.get(t, c.ID).State)
}

// A queue edit that removes every file can pass a nil or an empty keep
// list. Both must delete every file of that queued message.
func TestChatStagedFileQueueReleaseAll(t *testing.T) {
	t.Parallel()

	for name, keep := range map[string][]uuid.UUID{"Nil": nil, "Empty": {}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newStagedQueueFixture(t)
			ws := f.workspace(t)
			f.bind(t, uuid.NullUUID{UUID: ws, Valid: true})

			a, b, c := f.stage(t), f.stage(t), f.stage(t)
			q1, q2 := f.enqueue(t), f.enqueue(t)
			require.Len(t, f.queue(t, q1.ID, a.ID, b.ID), 2)
			require.Len(t, f.queue(t, q2.ID, c.ID), 1)
			before := f.get(t, c.ID)
			require.Empty(t, f.queue(t, q2.ID), "a nil ID list queues nothing")
			require.Empty(t, f.submit(t, f.message(t)), "a nil ID list submits nothing")

			n, err := f.fdb.DeleteChatStagedFilesRemovedFromQueuedMessage(f.ctx, forkdb.DeleteChatStagedFilesRemovedFromQueuedMessageParams{
				ChatID: f.chat.ID, QueuedMessageID: q1.ID, KeepIds: keep,
			})
			require.NoError(t, err)
			require.EqualValues(t, 2, n)
			f.requireGone(t, a.ID)
			f.requireGone(t, b.ID)
			require.Empty(t, f.promote(t, q1.ID, f.message(t)), "no removed file submits on promotion")
			require.Equal(t, before, f.get(t, c.ID), "another queued message keeps its files")
		})
	}
}

func TestChatStagedFileQueueRejects(t *testing.T) {
	t.Parallel()

	f := newStagedQueueFixture(t)
	other := newStagedQueueFixture(t)
	file := f.stage(t)

	foreign := other.enqueue(t)
	require.Empty(t, f.queue(t, foreign.ID, file.ID), "a queued message of another chat cannot take the file")
	require.Empty(t, f.submit(t, other.message(t), file.ID), "a message of another chat cannot take the file")

	uploading, err := f.fdb.InsertChatStagedFile(f.ctx, forkdb.InsertChatStagedFileParams{
		ID: uuid.New(), Name: "part.bin", MediaType: "application/octet-stream",
		SizeBytes: 10, RetentionSeconds: 3600, ChatID: f.chat.ID,
	})
	require.NoError(t, err)
	q := f.enqueue(t)
	require.Empty(t, f.queue(t, q.ID, uploading.ID), "an unfinished upload cannot be queued")
	require.Empty(t, f.submit(t, f.message(t), uploading.ID), "an unfinished upload cannot be submitted")

	_, err = f.sqlDB.ExecContext(f.ctx, `UPDATE chat_staged_files SET expires_at = now() - interval '1 second' WHERE id = $1`, file.ID)
	require.NoError(t, err)
	require.Empty(t, f.queue(t, q.ID, file.ID), "an expired file cannot be queued")
	require.Empty(t, f.submit(t, f.message(t), file.ID), "an expired file cannot be submitted")

	fresh := f.stage(t)
	for _, update := range []string{
		`UPDATE chat_staged_files SET state = 'queued' WHERE id = $1`,
		`UPDATE chat_staged_files SET state = 'pending' WHERE id = $1`,
	} {
		_, err = f.sqlDB.ExecContext(f.ctx, update, fresh.ID)
		require.True(t, database.IsCheckViolation(err), "the state needs its message: %v", err)
	}
}

func TestChatStagedFileSubmitReplay(t *testing.T) {
	t.Parallel()

	f := newStagedQueueFixture(t)
	file := f.stage(t)
	m1, m2 := f.message(t), f.message(t)

	require.Equal(t, []uuid.UUID{file.ID}, f.submit(t, m1, file.ID))
	got := f.get(t, file.ID)
	require.Equal(t, "pending", got.State)
	require.Equal(t, m1, got.MessageID.Int64)
	require.False(t, got.TargetWorkspaceID.Valid, "an unbound send has no pin yet")

	require.Equal(t, []uuid.UUID{file.ID}, f.submit(t, m1, file.ID), "the same message replays")
	require.Empty(t, f.submit(t, m2, file.ID), "another message cannot reuse the file")
	require.Empty(t, f.queue(t, f.enqueue(t).ID, file.ID), "a queued message cannot reuse the file")
	require.Equal(t, m1, f.get(t, file.ID).MessageID.Int64)
}

// TestChatStagedFilePinsQueuedTarget sends a file while the chat is bound to
// A, then rebinds the chat to B before the queued message enters the history.
// The file stays pinned to A and is never claimed for B.
func TestChatStagedFilePinsQueuedTarget(t *testing.T) {
	t.Parallel()

	f := newStagedQueueFixture(t)
	wsA, wsB := f.workspace(t), f.workspace(t)
	f.bind(t, uuid.NullUUID{UUID: wsA, Valid: true})

	file := f.stage(t)
	q := f.enqueue(t)
	require.Equal(t, []uuid.UUID{file.ID}, f.queue(t, q.ID, file.ID))
	_, err := f.claim(t)
	require.ErrorIs(t, err, sql.ErrNoRows, "a queued file is not deliverable")

	f.bind(t, uuid.NullUUID{UUID: wsB, Valid: true})
	require.Equal(t, wsA, f.get(t, file.ID).TargetWorkspaceID.UUID, "a rebind does not retarget a pinned file")

	require.Equal(t, []uuid.UUID{file.ID}, f.promote(t, q.ID, f.message(t)))
	got := f.get(t, file.ID)
	require.Equal(t, "pending", got.State)
	require.Equal(t, wsA, got.TargetWorkspaceID.UUID, "promotion keeps the pin")
	_, err = f.claim(t)
	require.ErrorIs(t, err, sql.ErrNoRows, "a file pinned to A is not claimed for B")

	failed, err := f.fdb.FailMismatchedChatStagedFiles(f.ctx, f.chat.ID)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{file.ID}, failed)
	got = f.get(t, file.ID)
	require.Equal(t, "failed", got.State)
	require.NotEmpty(t, got.Error)

	_, err = f.fdb.RetryChatStagedFile(f.ctx, forkdb.RetryChatStagedFileParams{ID: file.ID, ChatID: f.chat.ID})
	require.ErrorIs(t, err, sql.ErrNoRows, "a retry does not retarget the file to B")

	f.bind(t, uuid.NullUUID{UUID: wsA, Valid: true})
	retried, err := f.fdb.RetryChatStagedFile(f.ctx, forkdb.RetryChatStagedFileParams{ID: file.ID, ChatID: f.chat.ID})
	require.NoError(t, err)
	require.Equal(t, "pending", retried.State)
	claimed, err := f.claim(t)
	require.NoError(t, err)
	require.Equal(t, file.ID, claimed.ID, "the file is delivered once the chat is back on A")
}

// TestChatStagedFilePinsFirstBinding queues a file while the chat has no
// workspace, then binds A and rebinds B before the promotion. The file goes
// to A, the first binding.
func TestChatStagedFilePinsFirstBinding(t *testing.T) {
	t.Parallel()

	f := newStagedQueueFixture(t)
	wsA, wsB := f.workspace(t), f.workspace(t)

	queued, sent, staged := f.stage(t), f.stage(t), f.stage(t)
	q := f.enqueue(t)
	require.Equal(t, []uuid.UUID{queued.ID}, f.queue(t, q.ID, queued.ID))
	require.Equal(t, []uuid.UUID{sent.ID}, f.submit(t, f.message(t), sent.ID))
	require.False(t, f.get(t, queued.ID).TargetWorkspaceID.Valid)

	f.bind(t, uuid.NullUUID{UUID: wsA, Valid: true})
	f.bind(t, uuid.NullUUID{UUID: wsB, Valid: true})
	require.Equal(t, wsA, f.get(t, queued.ID).TargetWorkspaceID.UUID, "a queued file takes the first binding")
	require.Equal(t, wsA, f.get(t, sent.ID).TargetWorkspaceID.UUID, "a sent file takes the first binding")
	require.False(t, f.get(t, staged.ID).TargetWorkspaceID.Valid, "an unsent file takes no binding")

	f.bind(t, uuid.NullUUID{})
	require.Equal(t, wsA, f.get(t, queued.ID).TargetWorkspaceID.UUID, "an unbind keeps the pin")

	require.Equal(t, []uuid.UUID{queued.ID}, f.promote(t, q.ID, f.message(t)))
	require.Equal(t, wsA, f.get(t, queued.ID).TargetWorkspaceID.UUID)
}

func TestChatStagedFilePromoteSkipsExpired(t *testing.T) {
	t.Parallel()

	f := newStagedQueueFixture(t)
	live, expired := f.stage(t), f.stage(t)
	q := f.enqueue(t)
	require.Len(t, f.queue(t, q.ID, live.ID, expired.ID), 2)
	_, err := f.sqlDB.ExecContext(f.ctx, `UPDATE chat_staged_files SET expires_at = now() - interval '1 second' WHERE id = $1`, expired.ID)
	require.NoError(t, err)

	require.Equal(t, []uuid.UUID{live.ID}, f.promote(t, q.ID, f.message(t)))
	require.Equal(t, "queued", f.get(t, expired.ID).State, "an expired file is not promoted")

	// The promotion deletes the queued message, which gives the expired
	// file back for the purge.
	_, err = f.db.DeleteChatQueuedMessageReturningCount(f.ctx, database.DeleteChatQueuedMessageReturningCountParams{
		ID: q.ID, ChatID: f.chat.ID,
	})
	require.NoError(t, err)
	require.Equal(t, "pending", f.get(t, live.ID).State, "the promoted file stays with its message")
	require.Equal(t, "staged", f.get(t, expired.ID).State)
	n, err := f.fdb.DeleteExpiredChatStagedFiles(f.ctx, forkdb.DeleteExpiredChatStagedFilesParams{IdleSeconds: 60, LimitCount: 10})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
}

func TestChatStagedFileDeliveryAttempts(t *testing.T) {
	t.Parallel()

	f := newStagedQueueFixture(t)
	ws := f.workspace(t)
	f.bind(t, uuid.NullUUID{UUID: ws, Valid: true})
	file := f.stage(t)
	require.Equal(t, []uuid.UUID{file.ID}, f.submit(t, f.message(t), file.ID))

	first, err := f.claim(t)
	require.NoError(t, err)
	require.Equal(t, "delivering", first.State)
	require.EqualValues(t, 1, first.Attempts)
	_, err = f.claim(t)
	require.ErrorIs(t, err, sql.ErrNoRows, "a live lease holds the file")

	renewFirst := forkdb.RenewChatStagedFileLeaseParams{
		LeaseSeconds: 60, ID: file.ID, ChatID: f.chat.ID, AttemptID: first.AttemptID.UUID,
	}
	n, err := f.fdb.RenewChatStagedFileLease(f.ctx, renewFirst)
	require.NoError(t, err)
	require.EqualValues(t, 1, n, "the owner of a live lease can renew it")

	// The first attempt stalls and its lease runs out. Before any reclaim,
	// the expired attempt can no longer renew, publish or fail the file.
	_, err = f.sqlDB.ExecContext(f.ctx, `UPDATE chat_staged_files SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, file.ID)
	require.NoError(t, err)
	expired := f.get(t, file.ID)
	n, err = f.fdb.RenewChatStagedFileLease(f.ctx, renewFirst)
	require.NoError(t, err)
	require.Zero(t, n, "an expired attempt cannot renew")
	_, err = f.fdb.PublishChatStagedFileDelivery(f.ctx, forkdb.PublishChatStagedFileDeliveryParams{
		WorkspaceID: ws, AgentID: uuid.New(), Path: "/home/coder/.coder/chats/x/files/blob-st00000000.bin",
		ID: file.ID, ChatID: f.chat.ID, AttemptID: first.AttemptID.UUID,
	})
	require.ErrorIs(t, err, sql.ErrNoRows, "an expired attempt cannot publish")
	for _, final := range []bool{false, true} {
		n, err = f.fdb.FailChatStagedFileAttempt(f.ctx, forkdb.FailChatStagedFileAttemptParams{
			Final: final, Error: "expired", ID: file.ID, ChatID: f.chat.ID, AttemptID: first.AttemptID.UUID,
		})
		require.NoError(t, err)
		require.Zero(t, n, "an expired attempt cannot fail the file")
	}
	require.Equal(t, expired, f.get(t, file.ID), "an expired attempt changes nothing")

	second, err := f.claim(t)
	require.NoError(t, err)
	require.EqualValues(t, 2, second.Attempts, "the reclaim knows an earlier attempt ran")
	require.NotEqual(t, first.AttemptID.UUID, second.AttemptID.UUID)

	publish := forkdb.PublishChatStagedFileDeliveryParams{
		WorkspaceID: ws, AgentID: uuid.New(), Path: "/home/coder/.coder/chats/x/files/blob-st00000000.bin",
		ID: file.ID, ChatID: f.chat.ID, AttemptID: first.AttemptID.UUID,
	}
	_, err = f.fdb.PublishChatStagedFileDelivery(f.ctx, publish)
	require.ErrorIs(t, err, sql.ErrNoRows, "a stale attempt cannot publish")
	n, err = f.fdb.RenewChatStagedFileLease(f.ctx, forkdb.RenewChatStagedFileLeaseParams{
		LeaseSeconds: 60, ID: file.ID, ChatID: f.chat.ID, AttemptID: first.AttemptID.UUID,
	})
	require.NoError(t, err)
	require.Zero(t, n, "a stale attempt cannot renew")
	n, err = f.fdb.FailChatStagedFileAttempt(f.ctx, forkdb.FailChatStagedFileAttemptParams{
		Error: "stale", ID: file.ID, ChatID: f.chat.ID, AttemptID: first.AttemptID.UUID,
	})
	require.NoError(t, err)
	require.Zero(t, n, "a stale attempt cannot end the live one")
	got := f.get(t, file.ID)
	require.Equal(t, "delivering", got.State)
	require.Equal(t, second.AttemptID.UUID, got.AttemptID.UUID)
	n, err = f.fdb.DeleteChatStagedFileChunks(f.ctx, forkdb.DeleteChatStagedFileChunksParams{ID: file.ID, ChatID: f.chat.ID})
	require.NoError(t, err)
	require.Zero(t, n, "the bytes stay until the delivery is published")

	publish.AttemptID = second.AttemptID.UUID
	publish.WorkspaceID = uuid.New()
	_, err = f.fdb.PublishChatStagedFileDelivery(f.ctx, publish)
	require.ErrorIs(t, err, sql.ErrNoRows, "a delivery to another workspace cannot publish")
	publish.WorkspaceID = ws
	f.bind(t, uuid.NullUUID{UUID: f.workspace(t), Valid: true})
	_, err = f.fdb.PublishChatStagedFileDelivery(f.ctx, publish)
	require.ErrorIs(t, err, sql.ErrNoRows, "a delivery cannot publish after the chat moved")
	f.bind(t, uuid.NullUUID{UUID: ws, Valid: true})
	delivered, err := f.fdb.PublishChatStagedFileDelivery(f.ctx, publish)
	require.NoError(t, err)
	require.Equal(t, "delivered", delivered.State)
	require.Equal(t, publish.Path, delivered.DeliveredPath)
	require.False(t, delivered.LeaseExpiresAt.Valid)

	// The publish committed but its reply was lost. A replay changes nothing,
	// and a read tells the attempt that it published. The stale attempt
	// reads another attempt and does not count the delivery as its own.
	_, err = f.fdb.PublishChatStagedFileDelivery(f.ctx, publish)
	require.ErrorIs(t, err, sql.ErrNoRows, "a replayed publish changes nothing")
	got = f.get(t, file.ID)
	require.Equal(t, "delivered", got.State)
	require.Equal(t, second.AttemptID, got.AttemptID, "the delivered row names the attempt that published")
	require.NotEqual(t, first.AttemptID, got.AttemptID)
	require.Equal(t, delivered.UpdatedAt, got.UpdatedAt)

	n, err = f.fdb.DeleteChatStagedFileChunks(f.ctx, forkdb.DeleteChatStagedFileChunksParams{ID: file.ID, ChatID: f.chat.ID})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	usage, err := f.fdb.GetChatStagedFileUsage(f.ctx, f.chat.ID)
	require.NoError(t, err)
	require.Zero(t, usage.ChatBytes, "a delivery releases its reservation")
	require.Equal(t, "delivered", f.get(t, file.ID).State, "the delivered row stays as the record")
}

// A publish can wait for the chat lock in a transaction that began while
// the lease was live. now() stays at the start of the transaction, so the
// lease checks must read the statement clock.
func TestChatStagedFileLeaseEndsInsideTransaction(t *testing.T) {
	t.Parallel()

	f := newStagedQueueFixture(t)
	ws := f.workspace(t)
	f.bind(t, uuid.NullUUID{UUID: ws, Valid: true})
	file := f.stage(t)
	require.Equal(t, []uuid.UUID{file.ID}, f.submit(t, f.message(t), file.ID))
	first, err := f.claim(t)
	require.NoError(t, err)

	tx, err := f.sqlDB.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(f.ctx, `UPDATE chat_staged_files SET lease_expires_at = clock_timestamp() + interval '100 milliseconds' WHERE id = $1`, file.ID)
	require.NoError(t, err)
	var liveAtStart bool
	require.NoError(t, tx.QueryRowContext(f.ctx, `SELECT lease_expires_at > now() FROM chat_staged_files WHERE id = $1`, file.ID).Scan(&liveAtStart))
	require.True(t, liveAtStart, "the lease ends after the transaction starts")
	_, err = tx.ExecContext(f.ctx, `SELECT pg_sleep(0.2)`)
	require.NoError(t, err)
	var ended bool
	require.NoError(t, tx.QueryRowContext(f.ctx, `SELECT lease_expires_at <= clock_timestamp() FROM chat_staged_files WHERE id = $1`, file.ID).Scan(&ended))
	require.True(t, ended, "the lease ended before the statements below")

	q := forkdb.New(tx)
	publish := forkdb.PublishChatStagedFileDeliveryParams{
		WorkspaceID: ws, AgentID: uuid.New(), Path: "/home/coder/.coder/chats/x/files/blob-st00000000.bin",
		ID: file.ID, ChatID: f.chat.ID, AttemptID: first.AttemptID.UUID,
	}
	_, err = q.PublishChatStagedFileDelivery(f.ctx, publish)
	require.ErrorIs(t, err, sql.ErrNoRows, "a lease that ended inside the transaction cannot publish")
	n, err := q.RenewChatStagedFileLease(f.ctx, forkdb.RenewChatStagedFileLeaseParams{
		LeaseSeconds: 60, ID: file.ID, ChatID: f.chat.ID, AttemptID: first.AttemptID.UUID,
	})
	require.NoError(t, err)
	require.Zero(t, n, "a lease that ended inside the transaction cannot renew")
	for _, final := range []bool{false, true} {
		n, err = q.FailChatStagedFileAttempt(f.ctx, forkdb.FailChatStagedFileAttemptParams{
			Final: final, Error: "expired", ID: file.ID, ChatID: f.chat.ID, AttemptID: first.AttemptID.UUID,
		})
		require.NoError(t, err)
		require.Zero(t, n, "a lease that ended inside the transaction cannot fail the file")
	}

	// The same boundary makes the file claimable, and the new deadline
	// counts from the claim, not from the start of the transaction.
	var beforeClaim time.Time
	require.NoError(t, tx.QueryRowContext(f.ctx, `SELECT clock_timestamp()`).Scan(&beforeClaim))
	second, err := q.ClaimChatStagedFile(f.ctx, forkdb.ClaimChatStagedFileParams{
		AttemptID: uuid.New(), LeaseSeconds: 60, ChatID: f.chat.ID,
	})
	require.NoError(t, err, "a lease that ended inside the transaction is claimable")
	require.EqualValues(t, 2, second.Attempts)
	require.False(t, second.LeaseExpiresAt.Time.Before(beforeClaim.Add(60*time.Second)), "the lease deadline counts from the claim")

	_, err = q.PublishChatStagedFileDelivery(f.ctx, publish)
	require.ErrorIs(t, err, sql.ErrNoRows, "the replaced attempt still cannot publish")
	publish.AttemptID = second.AttemptID.UUID
	delivered, err := q.PublishChatStagedFileDelivery(f.ctx, publish)
	require.NoError(t, err)
	require.Equal(t, "delivered", delivered.State)
	require.NoError(t, tx.Commit())
}

// TestChatStagedFileClaimSerializesChat claims the files of one chat with
// two independent claimers, as two replicas would. The second claimer gets
// nothing while the oldest file has a live lease, even when both claim at
// once, so the files of a chat are delivered one at a time and in order.
func TestChatStagedFileClaimSerializesChat(t *testing.T) {
	t.Parallel()

	f := newStagedQueueFixture(t)
	ws := f.workspace(t)
	f.bind(t, uuid.NullUUID{UUID: ws, Valid: true})
	first, second := f.stage(t), f.stage(t)
	_, err := f.sqlDB.ExecContext(f.ctx, `UPDATE chat_staged_files SET created_at = created_at - interval '1 minute' WHERE id = $1`, first.ID)
	require.NoError(t, err)
	require.ElementsMatch(t, []uuid.UUID{first.ID, second.ID}, f.submit(t, f.message(t), first.ID, second.ID))

	// The first claimer holds its claim open. The second one waits for it
	// instead of skipping to the next file.
	tx, err := f.sqlDB.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	claimed, err := forkdb.New(tx).ClaimChatStagedFile(f.ctx, forkdb.ClaimChatStagedFileParams{
		AttemptID: uuid.New(), LeaseSeconds: 60, ChatID: f.chat.ID,
	})
	require.NoError(t, err)
	require.Equal(t, first.ID, claimed.ID, "the oldest file is claimed first")
	secondClaim := make(chan error, 1)
	go func() {
		_, err := f.claim(t)
		secondClaim <- err
	}()
	require.Eventually(t, func() bool {
		var waiting int
		err := f.sqlDB.QueryRowContext(f.ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting)
		return err == nil && waiting == 1
	}, testutil.WaitShort, testutil.IntervalFast, "the second claimer waits for the first one")
	require.NoError(t, tx.Commit())
	require.ErrorIs(t, testutil.RequireReceive(f.ctx, t, secondClaim), sql.ErrNoRows,
		"the second claimer reads the committed lease and claims nothing")

	_, err = f.claim(t)
	require.ErrorIs(t, err, sql.ErrNoRows, "a later file waits while an earlier one has a live lease")
	require.Equal(t, "pending", f.get(t, second.ID).State)

	// An expired lease gives the oldest file back, not the next one.
	_, err = f.sqlDB.ExecContext(f.ctx, `UPDATE chat_staged_files SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`, first.ID)
	require.NoError(t, err)
	reclaimed, err := f.claim(t)
	require.NoError(t, err)
	require.Equal(t, first.ID, reclaimed.ID)
	require.EqualValues(t, 2, reclaimed.Attempts)

	n, err := f.fdb.FailChatStagedFileAttempt(f.ctx, forkdb.FailChatStagedFileAttemptParams{
		Final: true, Error: "failed", ID: first.ID, ChatID: f.chat.ID, AttemptID: reclaimed.AttemptID.UUID,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	next, err := f.claim(t)
	require.NoError(t, err)
	require.Equal(t, second.ID, next.ID, "the next file is claimable once the earlier one ends")
}

func TestChatStagedFileFailAttempt(t *testing.T) {
	t.Parallel()

	f := newStagedQueueFixture(t)
	ws := f.workspace(t)
	f.bind(t, uuid.NullUUID{UUID: ws, Valid: true})
	file := f.stage(t)
	require.Equal(t, []uuid.UUID{file.ID}, f.submit(t, f.message(t), file.ID))

	fail := func(attemptID uuid.UUID, final bool) int64 {
		n, err := f.fdb.FailChatStagedFileAttempt(f.ctx, forkdb.FailChatStagedFileAttemptParams{
			Final: final, Error: "agent offline", ID: file.ID, ChatID: f.chat.ID, AttemptID: attemptID,
		})
		require.NoError(t, err)
		return n
	}
	claimed, err := f.claim(t)
	require.NoError(t, err)
	require.Zero(t, fail(uuid.New(), false), "another attempt cannot end this one")
	require.EqualValues(t, 1, fail(claimed.AttemptID.UUID, false))
	got := f.get(t, file.ID)
	require.Equal(t, "pending", got.State, "a transient failure waits for the next claim")
	require.Equal(t, "agent offline", got.Error)
	require.False(t, got.LeaseExpiresAt.Valid)

	claimed, err = f.claim(t)
	require.NoError(t, err)
	require.Empty(t, claimed.Error, "a claim clears the last error")
	require.EqualValues(t, 2, claimed.Attempts, "a claim after a failed attempt knows the file may exist")
	require.EqualValues(t, 1, fail(claimed.AttemptID.UUID, true))
	require.Equal(t, "failed", f.get(t, file.ID).State)
	_, err = f.claim(t)
	require.ErrorIs(t, err, sql.ErrNoRows, "a failed file waits for a retry")

	retried, err := f.fdb.RetryChatStagedFile(f.ctx, forkdb.RetryChatStagedFileParams{ID: file.ID, ChatID: f.chat.ID})
	require.NoError(t, err)
	require.Equal(t, "pending", retried.State)
	require.Empty(t, retried.Error)
	require.Equal(t, ws, retried.TargetWorkspaceID.UUID)
	claimed, err = f.claim(t)
	require.NoError(t, err)
	require.EqualValues(t, 3, claimed.Attempts, "a retry keeps the attempt count")
}

func TestChatStagedFileQueuedChatDelete(t *testing.T) {
	t.Parallel()

	f := newStagedQueueFixture(t)
	file := f.stage(t)
	q := f.enqueue(t)
	require.Equal(t, []uuid.UUID{file.ID}, f.queue(t, q.ID, file.ID))

	_, err := f.sqlDB.ExecContext(f.ctx, `DELETE FROM chats WHERE id = $1`, f.chat.ID)
	require.NoError(t, err)
	_, err = f.fdb.GetChatStagedFile(f.ctx, forkdb.GetChatStagedFileParams{ID: file.ID, ChatID: f.chat.ID})
	require.ErrorIs(t, err, sql.ErrNoRows, "the file goes with the chat")
}
