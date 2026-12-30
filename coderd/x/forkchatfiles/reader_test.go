package forkchatfiles_test

import (
	"context"
	"errors"
	"io"
	"math/rand"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/forkchatfiles"
	"github.com/coder/coder/v2/testutil"
)

// pieceStore calls onPiece before each piece query, and cuts bytes off the end
// of each piece.
type pieceStore struct {
	database.Store
	onPiece func(context.Context, forkdb.GetChatFilePieceParams) error
	cut     int
}

type pieceQueries struct {
	forkdb.Store
	onPiece func(context.Context, forkdb.GetChatFilePieceParams) error
	cut     int
}

func (s pieceStore) ForkUnwrap() database.Store { return s.Store }
func (s pieceStore) ForkWrap(q forkdb.Store) forkdb.Store {
	return pieceQueries{Store: q, onPiece: s.onPiece, cut: s.cut}
}

func (q pieceQueries) GetChatFilePiece(ctx context.Context, arg forkdb.GetChatFilePieceParams) ([]byte, error) {
	if err := q.onPiece(ctx, arg); err != nil {
		return nil, err
	}
	piece, err := q.Store.GetChatFilePiece(ctx, arg)
	return piece[:max(0, len(piece)-q.cut)], err
}

func insertFile(t *testing.T, db database.Store, data []byte) forkdb.GetChatFileInfoRow {
	t.Helper()
	row, err := db.InsertChatFile(testutil.Context(t, testutil.WaitLong), database.InsertChatFileParams{
		OwnerID:        dbgen.User(t, db, database.User{}).ID,
		OrganizationID: dbgen.Organization(t, db, database.Organization{}).ID,
		Name:           "a.bin", Mimetype: "application/octet-stream", Data: data,
	})
	require.NoError(t, err)
	return forkdb.GetChatFileInfoRow{ID: row.ID, SizeBytes: int64(len(data))}
}

// The tests are not parallel: they share the piece queries of the process.
//
//nolint:paralleltest
func TestReader(t *testing.T) {
	const piece = forkchatfiles.PieceBytes
	data := make([]byte, 2*piece+1000)
	_, _ = rand.New(rand.NewSource(1)).Read(data) //nolint:gosec // Test data.
	db, _, rawDB := dbtestutil.NewDBWithSQLDB(t)
	info := insertFile(t, db, data)

	t.Run("Pieces", func(t *testing.T) {
		var starts []int32
		store := pieceStore{Store: db, onPiece: func(_ context.Context, arg forkdb.GetChatFilePieceParams) error {
			require.LessOrEqual(t, arg.Length, int32(piece))
			starts = append(starts, arg.StartAt)
			return nil
		}}
		reader, err := forkchatfiles.NewReader(testutil.Context(t, testutil.WaitLong), store, info)
		require.NoError(t, err)
		got, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.Equal(t, uuid.NewSHA1(uuid.Nil, data), uuid.NewSHA1(uuid.Nil, got))
		require.Equal(t, []int32{1, piece + 1, 2*piece + 1}, starts)

		// A range over the end of a piece.
		_, err = reader.Seek(-piece-1010, io.SeekEnd)
		require.NoError(t, err)
		part := make([]byte, 20)
		_, err = io.ReadFull(reader, part)
		require.NoError(t, err)
		require.Equal(t, data[piece-10:piece+10], part)

		// Fewer bytes than the file has are not its end.
		longer := info
		longer.SizeBytes++
		reader, err = forkchatfiles.NewReader(testutil.Context(t, testutil.WaitLong), db, longer)
		require.NoError(t, err)
		_, err = io.ReadAll(reader)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	})

	t.Run("TwoQueriesAtOnce", func(t *testing.T) {
		ctx := testutil.Context(t, testutil.WaitLong)
		entered, release := make(chan struct{}, 8), make(chan error)
		store := pieceStore{Store: db, onPiece: func(context.Context, forkdb.GetChatFilePieceParams) error {
			entered <- struct{}{}
			return <-release
		}}
		read := func(ctx context.Context) <-chan error {
			reader, err := forkchatfiles.NewReader(ctx, store, info)
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() {
				_, err := reader.Read(make([]byte, 1))
				done <- err
			}()
			return done
		}
		first, second := read(ctx), read(ctx)
		testutil.RequireReceive(ctx, t, entered)
		testutil.RequireReceive(ctx, t, entered)

		// The third waits, and gives up with its context.
		waitCtx, cancel := context.WithCancel(ctx)
		third := read(waitCtx)
		select {
		case <-entered:
			t.Fatal("a third query ran")
		case <-time.After(testutil.IntervalFast):
		}
		cancel()
		require.ErrorIs(t, testutil.RequireReceive(ctx, t, third), context.Canceled)

		// A failed query and a reader that keeps its piece both free their
		// place.
		failed := xerrors.New("query failed")
		testutil.RequireSend(ctx, t, release, failed)
		testutil.RequireSend(ctx, t, release, nil)
		require.ErrorIs(t, errors.Join(testutil.RequireReceive(ctx, t, first), testutil.RequireReceive(ctx, t, second)), failed)
		fourth, fifth := read(ctx), read(ctx)
		testutil.RequireReceive(ctx, t, entered)
		testutil.RequireReceive(ctx, t, entered)
		testutil.RequireSend(ctx, t, release, nil)
		testutil.RequireSend(ctx, t, release, nil)
		require.NoError(t, testutil.RequireReceive(ctx, t, fourth))
		require.NoError(t, testutil.RequireReceive(ctx, t, fifth))
	})

	t.Run("ShortPiece", func(t *testing.T) {
		store := pieceStore{Store: db, cut: 1, onPiece: func(context.Context, forkdb.GetChatFilePieceParams) error { return nil }}
		reader, err := forkchatfiles.NewReader(testutil.Context(t, testutil.WaitLong), store, info)
		require.NoError(t, err)
		n, err := reader.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.Zero(t, n)
	})

	t.Run("KeepsItsError", func(t *testing.T) {
		failed := xerrors.New("query failed")
		failures := []error{failed}
		store := pieceStore{Store: db, onPiece: func(context.Context, forkdb.GetChatFilePieceParams) error {
			if len(failures) == 0 {
				return nil
			}
			err := failures[0]
			failures = failures[1:]
			return err
		}}
		reader, err := forkchatfiles.NewReader(testutil.Context(t, testutil.WaitLong), store, info)
		require.NoError(t, err)
		// The query would work again for the second read.
		for range 2 {
			_, err = reader.Read(make([]byte, 1))
			require.ErrorIs(t, err, failed)
			require.ErrorIs(t, reader.Err(), failed)
		}
	})

	t.Run("DeletedMidway", func(t *testing.T) {
		ctx := testutil.Context(t, testutil.WaitLong)
		reader, err := forkchatfiles.NewReader(ctx, db, info)
		require.NoError(t, err)
		_, err = io.ReadFull(reader, make([]byte, piece))
		require.NoError(t, err)
		_, err = rawDB.ExecContext(ctx, "DELETE FROM chat_files WHERE id = $1", info.ID)
		require.NoError(t, err)
		_, err = io.ReadAll(reader)
		require.ErrorContains(t, err, "deleted while it was read")
		require.Equal(t, err, reader.Err())
	})
}
