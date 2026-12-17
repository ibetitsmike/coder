package forkdb_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

func TestChatStagedFileUpload(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitShort)
	chat := wakeupTestChat(t, db)
	other := wakeupTestChat(t, db)

	// Synthetic bytes that are not valid UTF-8, so a text round trip would
	// change them.
	data := bytes.Repeat([]byte{0x00, 0xff, 0x80, 0x0a}, 1024)
	file, err := fdb.InsertChatStagedFile(ctx, forkdb.InsertChatStagedFileParams{
		ID: uuid.New(), Name: "blob.bin", MediaType: "application/octet-stream",
		SizeBytes: int64(len(data)), RetentionSeconds: 3600, ChatID: chat.ID,
	})
	require.NoError(t, err)
	require.Equal(t, "uploading", file.State)
	require.Equal(t, chat.OwnerID, file.OwnerID, "the owner comes from the chat")
	require.Equal(t, chat.OrganizationID, file.OrganizationID, "the organization comes from the chat")

	chunk := func(chatID uuid.UUID, b []byte) int64 {
		n, err := fdb.InsertChatStagedFileChunk(ctx, forkdb.InsertChatStagedFileChunkParams{
			Data: b, StagedFileID: file.ID, ChatID: chatID,
		})
		require.NoError(t, err)
		return n
	}
	require.Zero(t, chunk(other.ID, data[:10]), "another chat cannot write the file")
	require.EqualValues(t, 1, chunk(chat.ID, data[:3000]))
	require.Zero(t, chunk(chat.ID, data[:2000]), "a chunk cannot pass the reserved size")

	sum := sha256.Sum256(data)
	_, err = fdb.FinishChatStagedFileUpload(ctx, forkdb.FinishChatStagedFileUploadParams{
		Sha256: sum[:], ID: file.ID, ChatID: chat.ID,
	})
	require.ErrorIs(t, err, sql.ErrNoRows, "an incomplete upload cannot finish")

	require.EqualValues(t, 1, chunk(chat.ID, data[3000:]))
	staged, err := fdb.FinishChatStagedFileUpload(ctx, forkdb.FinishChatStagedFileUploadParams{
		Sha256: sum[:], ID: file.ID, ChatID: chat.ID,
	})
	require.NoError(t, err)
	require.Equal(t, "staged", staged.State)
	require.EqualValues(t, len(data), staged.ReceivedBytes)
	require.Zero(t, chunk(chat.ID, nil), "a staged file takes no more chunks")

	var got []byte
	for seq := int32(0); ; seq++ {
		b, err := fdb.GetChatStagedFileChunk(ctx, forkdb.GetChatStagedFileChunkParams{
			StagedFileID: file.ID, ChatID: chat.ID, Seq: seq,
		})
		if seq == 2 {
			require.ErrorIs(t, err, sql.ErrNoRows)
			break
		}
		require.NoError(t, err)
		got = append(got, b...)
	}
	require.Equal(t, data, got, "the chunks read back as the exact bytes")
	_, err = fdb.GetChatStagedFileChunk(ctx, forkdb.GetChatStagedFileChunkParams{
		StagedFileID: file.ID, ChatID: other.ID, Seq: 0,
	})
	require.ErrorIs(t, err, sql.ErrNoRows, "another chat cannot read the file")

	usage, err := fdb.GetChatStagedFileUsage(ctx, chat.ID)
	require.NoError(t, err)
	require.EqualValues(t, len(data), usage.ChatBytes)
	require.EqualValues(t, 1, usage.ChatFiles)
	require.EqualValues(t, len(data), usage.OrganizationBytes)

	n, err := fdb.DeleteChatStagedFile(ctx, forkdb.DeleteChatStagedFileParams{ID: file.ID, ChatID: chat.ID})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	usage, err = fdb.GetChatStagedFileUsage(ctx, chat.ID)
	require.NoError(t, err)
	require.Zero(t, usage.ChatBytes, "a cancel releases the bytes")
	require.Zero(t, usage.ChatFiles)
	_, err = fdb.GetChatStagedFileChunk(ctx, forkdb.GetChatStagedFileChunkParams{
		StagedFileID: file.ID, ChatID: chat.ID, Seq: 0,
	})
	require.ErrorIs(t, err, sql.ErrNoRows, "the chunks go with the file")
}

func TestChatStagedFileQuotaLock(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	ctx := testutil.Context(t, testutil.WaitShort)
	chat := wakeupTestChat(t, db)

	// The first reservation holds the lock and an uncommitted row.
	reserved := make(chan error, 1)
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- forkdb.InTx(db, func(_ database.Store, ftx forkdb.Store) error {
			if err := ftx.AcquireChatStagedFileQuotaLock(ctx, chat.ID); err != nil {
				reserved <- err
				return err
			}
			_, err := ftx.InsertChatStagedFile(ctx, forkdb.InsertChatStagedFileParams{
				ID: uuid.New(), Name: "a.bin", MediaType: "application/octet-stream",
				SizeBytes: 1000, RetentionSeconds: 3600, ChatID: chat.ID,
			})
			reserved <- err
			<-release
			return err
		}, nil)
	}()
	require.NoError(t, testutil.RequireReceive(ctx, t, reserved))

	// Without the lock the second reservation would read the usage at once
	// and miss the first row.
	secondUsage := make(chan forkdb.GetChatStagedFileUsageRow, 1)
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- forkdb.InTx(db, func(_ database.Store, ftx forkdb.Store) error {
			if err := ftx.AcquireChatStagedFileQuotaLock(ctx, chat.ID); err != nil {
				return err
			}
			usage, err := ftx.GetChatStagedFileUsage(ctx, chat.ID)
			if err != nil {
				return err
			}
			secondUsage <- usage
			return nil
		}, nil)
	}()
	require.Eventually(t, func() bool {
		var waiting int
		err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_locks
			WHERE locktype = 'advisory' AND NOT granted
				AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&waiting)
		return err == nil && waiting == 1
	}, testutil.WaitShort, testutil.IntervalFast, "the second reservation waits for the lock")
	close(release)
	require.NoError(t, testutil.RequireReceive(ctx, t, firstDone))
	usage := testutil.RequireReceive(ctx, t, secondUsage)
	require.NoError(t, testutil.RequireReceive(ctx, t, secondDone))
	require.EqualValues(t, 1000, usage.ChatBytes, "the second reservation waits and sees the first one")
	require.EqualValues(t, 1000, usage.OrganizationBytes)
}

// TestDeleteExpiredChatStagedFilesSkipsLockedRows holds a refresh of a stale
// file open in one transaction while the purge runs in another. The purge
// must skip the row instead of waiting and then deleting the refreshed file.
func TestDeleteExpiredChatStagedFilesSkipsLockedRows(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// stale makes the file eligible for the purge.
		stale string
		// refresh keeps the file in the open transaction.
		refresh func(ctx context.Context, tx *sql.Tx, file forkdb.ChatStagedFile) error
	}{
		{
			name:  "UploadChunk",
			stale: `UPDATE chat_staged_files SET updated_at = now() - interval '1 hour' WHERE id = $1`,
			refresh: func(ctx context.Context, tx *sql.Tx, file forkdb.ChatStagedFile) error {
				n, err := forkdb.New(tx).InsertChatStagedFileChunk(ctx, forkdb.InsertChatStagedFileChunkParams{
					Data: []byte{0x00, 0xff}, StagedFileID: file.ID, ChatID: file.ChatID,
				})
				if err == nil && n != 1 {
					err = xerrors.Errorf("chunk wrote %d rows", n)
				}
				return err
			},
		},
		{
			name: "LeaseRenewal",
			stale: `UPDATE chat_staged_files SET state = 'delivering', attempt_id = gen_random_uuid(),
				message_id = (SELECT max(id) FROM chat_messages WHERE chat_id = chat_staged_files.chat_id),
				lease_expires_at = now() - interval '1 minute', expires_at = now() - interval '1 minute' WHERE id = $1`,
			refresh: func(ctx context.Context, tx *sql.Tx, file forkdb.ChatStagedFile) error {
				_, err := tx.ExecContext(ctx, `UPDATE chat_staged_files
					SET lease_expires_at = now() + interval '1 hour' WHERE id = $1`, file.ID)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
			fdb := mustFrom(t, db)
			ctx := testutil.Context(t, testutil.WaitLong)
			chat := wakeupTestChat(t, db)
			dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID})
			purge := forkdb.DeleteExpiredChatStagedFilesParams{IdleSeconds: 60, LimitCount: 100}

			file, err := fdb.InsertChatStagedFile(ctx, forkdb.InsertChatStagedFileParams{
				ID: uuid.New(), Name: "blob.bin", MediaType: "application/octet-stream",
				SizeBytes: 1000, RetentionSeconds: 3600, ChatID: chat.ID,
			})
			require.NoError(t, err)
			_, err = sqlDB.ExecContext(ctx, tc.stale, file.ID)
			require.NoError(t, err)

			tx, err := sqlDB.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			require.NoError(t, tc.refresh(ctx, tx, file))

			type result struct {
				n   int64
				err error
			}
			purged := make(chan result, 1)
			go func() {
				n, err := fdb.DeleteExpiredChatStagedFiles(ctx, purge)
				purged <- result{n, err}
			}()
			waitCtx, cancel := context.WithTimeout(ctx, testutil.WaitShort)
			defer cancel()
			select {
			case r := <-purged:
				require.NoError(t, r.err)
				require.Zero(t, r.n, "the purge skips the row that the open transaction holds")
			case <-waitCtx.Done():
				require.NoError(t, tx.Commit())
				r := testutil.RequireReceive(ctx, t, purged)
				t.Fatalf("the purge waited for the open transaction and then deleted %d rows (err %v)", r.n, r.err)
			}
			require.NoError(t, tx.Commit())

			n, err := fdb.DeleteExpiredChatStagedFiles(ctx, purge)
			require.NoError(t, err)
			require.Zero(t, n, "the refreshed file stays")
			_, err = fdb.GetChatStagedFile(ctx, forkdb.GetChatStagedFileParams{ID: file.ID, ChatID: chat.ID})
			require.NoError(t, err)

			// Once the file goes stale again, the purge reclaims it.
			_, err = sqlDB.ExecContext(ctx, tc.stale, file.ID)
			require.NoError(t, err)
			n, err = fdb.DeleteExpiredChatStagedFiles(ctx, purge)
			require.NoError(t, err)
			require.EqualValues(t, 1, n)
			var chunks int
			require.NoError(t, sqlDB.QueryRowContext(ctx,
				`SELECT count(*) FROM chat_staged_file_chunks WHERE staged_file_id = $1`, file.ID).Scan(&chunks))
			require.Zero(t, chunks, "the chunks go with the file")
		})
	}
}

func TestChatStagedFileDeliveringNeedsLease(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitShort)
	chat := wakeupTestChat(t, db)
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID})
	file, err := fdb.InsertChatStagedFile(ctx, forkdb.InsertChatStagedFileParams{
		ID: uuid.New(), Name: "blob.bin", MediaType: "application/octet-stream",
		SizeBytes: 1000, RetentionSeconds: 3600, ChatID: chat.ID,
	})
	require.NoError(t, err)

	for _, update := range []string{
		`UPDATE chat_staged_files SET state = 'delivering', message_id = $2, attempt_id = gen_random_uuid() WHERE id = $1`,
		`UPDATE chat_staged_files SET state = 'delivering', message_id = $2, lease_expires_at = now() + interval '1 minute' WHERE id = $1`,
	} {
		_, err = sqlDB.ExecContext(ctx, update, file.ID, msg.ID)
		require.True(t, database.IsCheckViolation(err), "a delivery needs an attempt and a lease: %v", err)
	}
}

func TestUpsertChatOrganizationStagedFilePolicy(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitShort)
	chat := wakeupTestChat(t, db)

	_, err := fdb.GetChatOrganizationStagedFilePolicy(ctx, chat.OrganizationID)
	require.ErrorIs(t, err, sql.ErrNoRows, "an organization starts without a policy")

	_, err = fdb.UpsertChatOrganizationStagedFilePolicy(ctx, forkdb.UpsertChatOrganizationStagedFilePolicyParams{
		OrganizationID:    chat.OrganizationID,
		MaxFileBytes:      sql.NullInt64{Int64: 1 << 20, Valid: true},
		AllowedMediaTypes: []string{"image/*"},
		BlockedMediaTypes: []string{"image/svg+xml"},
	})
	require.NoError(t, err)
	got, err := fdb.GetChatOrganizationStagedFilePolicy(ctx, chat.OrganizationID)
	require.NoError(t, err)
	require.EqualValues(t, 1<<20, got.MaxFileBytes.Int64)
	require.False(t, got.RetentionSeconds.Valid)
	require.Equal(t, []string{"image/*"}, got.AllowedMediaTypes)
	require.Equal(t, []string{"image/svg+xml"}, got.BlockedMediaTypes)

	_, err = fdb.UpsertChatOrganizationStagedFilePolicy(ctx, forkdb.UpsertChatOrganizationStagedFilePolicyParams{
		OrganizationID:    chat.OrganizationID,
		MaxFileBytes:      sql.NullInt64{Int64: 100<<20 + 1, Valid: true},
		AllowedMediaTypes: []string{},
		BlockedMediaTypes: []string{},
	})
	require.True(t, database.IsCheckViolation(err), "the file limit cannot pass the 100 MiB ceiling: %v", err)
}
