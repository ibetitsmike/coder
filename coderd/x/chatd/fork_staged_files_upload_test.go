package chatd_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"io"
	"math/rand"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/testutil"
)

// chunkHookStore runs hook before each chunk append and passes the append
// on only when hook returns no error.
type chunkHookStore struct {
	forkdb.Store
	calls int
	hook  func(ctx context.Context, call int, arg forkdb.InsertChatStagedFileChunkParams) error
}

func (s *chunkHookStore) InsertChatStagedFileChunk(ctx context.Context, arg forkdb.InsertChatStagedFileChunkParams) (int64, error) {
	s.calls++
	if s.hook != nil {
		if err := s.hook(ctx, s.calls, arg); err != nil {
			return 0, err
		}
	}
	return s.Store.InsertChatStagedFileChunk(ctx, arg)
}

func TestWriteStagedFile(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	org := dbgen.Organization(t, db, database.Organization{})
	model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: org.ID})
	newChat := func(t *testing.T) database.Chat {
		user := dbgen.User(t, db, database.User{})
		dbgen.OrganizationMember(t, db, database.OrganizationMember{UserID: user.ID, OrganizationID: org.ID})
		return dbgen.Chat(t, db, database.Chat{OrganizationID: org.ID, OwnerID: user.ID, LastModelConfigID: model.ID})
	}
	reserve := func(ctx context.Context, t *testing.T, chat database.Chat, size int64) forkdb.ChatStagedFile {
		file, err := chatd.ReserveStagedFile(ctx, db, chat.ID, "blob.bin", "application/octet-stream", size)
		require.NoError(t, err)
		return file
	}
	// requireReleased checks that a failed upload left no file, no chunk
	// and no reserved byte behind.
	requireReleased := func(ctx context.Context, t *testing.T, file forkdb.ChatStagedFile) {
		t.Helper()
		_, err := fdb.GetChatStagedFile(ctx, forkdb.GetChatStagedFileParams{ID: file.ID, ChatID: file.ChatID})
		require.ErrorIs(t, err, sql.ErrNoRows)
		_, err = fdb.GetChatStagedFileChunk(ctx, forkdb.GetChatStagedFileChunkParams{StagedFileID: file.ID, ChatID: file.ChatID, Seq: 0})
		require.ErrorIs(t, err, sql.ErrNoRows)
		usage, err := fdb.GetChatStagedFileUsage(ctx, file.ChatID)
		require.NoError(t, err)
		require.Zero(t, usage.ChatBytes)
		require.Zero(t, usage.ChatFiles)
	}
	synthetic := func(size int) []byte {
		data := make([]byte, size)
		_, _ = rand.New(rand.NewSource(int64(size))).Read(data) //nolint:gosec // Synthetic test bytes.
		return data
	}
	// Two full chunks and a partial one.
	const multiChunkSize = 2*chatd.StagedFileChunkBytes + chatd.StagedFileChunkBytes/2 + 7

	t.Run("MultiChunkRoundTrip", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		chat := newChat(t)
		data := synthetic(multiChunkSize)
		file := reserve(ctx, t, chat, int64(len(data)))

		staged, err := chatd.WriteStagedFile(ctx, fdb, file, bytes.NewReader(data))
		require.NoError(t, err)
		require.Equal(t, "staged", staged.State)
		require.EqualValues(t, len(data), staged.ReceivedBytes)
		sum := sha256.Sum256(data)
		require.Equal(t, sum[:], staged.Sha256)

		var stored []byte
		for seq := int32(0); seq < 3; seq++ {
			chunk, err := fdb.GetChatStagedFileChunk(ctx, forkdb.GetChatStagedFileChunkParams{StagedFileID: file.ID, ChatID: chat.ID, Seq: seq})
			require.NoError(t, err)
			require.LessOrEqual(t, len(chunk), chatd.StagedFileChunkBytes)
			stored = append(stored, chunk...)
		}
		_, err = fdb.GetChatStagedFileChunk(ctx, forkdb.GetChatStagedFileChunkParams{StagedFileID: file.ID, ChatID: chat.ID, Seq: 3})
		require.ErrorIs(t, err, sql.ErrNoRows)
		require.True(t, bytes.Equal(data, stored), "the stored chunks hold the exact bytes in order")
	})

	t.Run("Empty", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		file := reserve(ctx, t, newChat(t), 0)
		staged, err := chatd.WriteStagedFile(ctx, fdb, file, bytes.NewReader(nil))
		require.NoError(t, err)
		require.Equal(t, "staged", staged.State)
		sum := sha256.Sum256(nil)
		require.Equal(t, sum[:], staged.Sha256)
	})

	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"ShortBody", synthetic(9)},
		{"LongBody", synthetic(11)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			file := reserve(ctx, t, newChat(t), 10)
			_, err := chatd.WriteStagedFile(ctx, fdb, file, bytes.NewReader(tc.body))
			require.ErrorIs(t, err, chatd.ErrStagedFileBody)
			requireReleased(ctx, t, file)
		})
	}

	t.Run("BodyReadError", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		file := reserve(ctx, t, newChat(t), multiChunkSize)
		readErr := xerrors.New("client went away")
		body := io.MultiReader(bytes.NewReader(synthetic(chatd.StagedFileChunkBytes+3)), iotest.ErrReader(readErr))
		_, err := chatd.WriteStagedFile(ctx, fdb, file, body)
		require.ErrorIs(t, err, readErr)
		requireReleased(ctx, t, file)
	})

	// The second append reaches the database and then reports an error, so
	// its result is unknown to the writer. The upload fails without a
	// retry and leaves nothing behind.
	t.Run("FailedAppend", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		file := reserve(ctx, t, newChat(t), multiChunkSize)
		appendErr := xerrors.New("connection reset")
		store := &chunkHookStore{Store: fdb}
		store.hook = func(ctx context.Context, call int, arg forkdb.InsertChatStagedFileChunkParams) error {
			if call < 2 {
				return nil
			}
			rows, err := fdb.InsertChatStagedFileChunk(ctx, arg)
			require.NoError(t, err)
			require.EqualValues(t, 1, rows)
			return appendErr
		}
		_, err := chatd.WriteStagedFile(ctx, store, file, bytes.NewReader(synthetic(multiChunkSize)))
		require.ErrorIs(t, err, appendErr)
		require.Equal(t, 2, store.calls, "a failed append is not retried")
		requireReleased(ctx, t, file)
	})

	t.Run("CanceledDuringUpload", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		file := reserve(ctx, t, newChat(t), multiChunkSize)
		store := &chunkHookStore{Store: fdb}
		store.hook = func(ctx context.Context, call int, _ forkdb.InsertChatStagedFileChunkParams) error {
			if call == 2 {
				deleted, err := fdb.DeleteChatStagedFile(ctx, forkdb.DeleteChatStagedFileParams{ID: file.ID, ChatID: file.ChatID})
				require.NoError(t, err)
				require.EqualValues(t, 1, deleted)
			}
			return nil
		}
		_, err := chatd.WriteStagedFile(ctx, store, file, bytes.NewReader(synthetic(multiChunkSize)))
		require.ErrorIs(t, err, chatd.ErrStagedFileGone)
		require.Equal(t, 2, store.calls, "the upload stops at the first refused append")
		requireReleased(ctx, t, file)
	})
}
