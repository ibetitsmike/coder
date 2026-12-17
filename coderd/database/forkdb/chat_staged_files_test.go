package forkdb_test

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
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
