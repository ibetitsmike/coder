// Package forkchatfiles is fork code: it reads chat files that are too large
// to hold in memory.
package forkchatfiles

import (
	"context"
	"database/sql"
	"errors"
	"io"

	"github.com/google/uuid"
	"golang.org/x/sync/semaphore"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// PieceBytes is how much of a file a Reader holds in memory.
const PieceBytes = 4 << 20

// pieceQueries bounds the piece queries of this process. Postgres
// decompresses a compressed file up to the end of the piece for each one.
var pieceQueries = semaphore.NewWeighted(2)

// Reader reads a chat file from the database in pieces. A read that needs a
// piece waits for its turn until the context of the Reader ends. A Reader
// is not safe for concurrent use, and it keeps failing after an error.
type Reader struct {
	ctx  context.Context
	db   forkdb.Store
	id   uuid.UUID
	size int64

	offset int64
	// piece holds the bytes of the file from start.
	piece []byte
	start int64
	err   error
}

var _ io.ReadSeeker = (*Reader)(nil)

// NewReader returns a Reader of the file that info describes. ctx is the
// context of every query, so its actor must be able to read the file.
func NewReader(ctx context.Context, db database.Store, info forkdb.GetChatFileInfoRow) (*Reader, error) {
	fdb, err := forkdb.From(db)
	if err != nil {
		return nil, xerrors.Errorf("fork queries: %w", err)
	}
	return &Reader{ctx: ctx, db: fdb, id: info.ID, size: info.SizeBytes}, nil
}

// Read never reports the end of the file before all of its bytes were read.
func (r *Reader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	if r.offset >= r.size {
		return 0, io.EOF
	}
	if r.offset < r.start || r.offset >= r.start+int64(len(r.piece)) {
		if r.err = r.load(); r.err != nil {
			return 0, r.err
		}
	}
	n := copy(p, r.piece[r.offset-r.start:])
	r.offset += int64(n)
	return n, nil
}

func (r *Reader) load() error {
	r.piece = nil
	if err := pieceQueries.Acquire(r.ctx, 1); err != nil {
		return xerrors.Errorf("wait to read chat file: %w", err)
	}
	defer pieceQueries.Release(1)
	length := min(PieceBytes, r.size-r.offset)
	piece, err := r.db.GetChatFilePiece(r.ctx, forkdb.GetChatFilePieceParams{
		ID:      r.id,
		StartAt: int32(r.offset + 1), //nolint:gosec // Postgres limits a value to 1 GiB.
		Length:  int32(length),       //nolint:gosec // At most PieceBytes.
	})
	if errors.Is(err, sql.ErrNoRows) {
		return xerrors.Errorf("chat file was deleted while it was read: %w", err)
	}
	if err != nil {
		return xerrors.Errorf("read chat file: %w", err)
	}
	if int64(len(piece)) != length {
		return xerrors.Errorf("read chat file: %w", io.ErrUnexpectedEOF)
	}
	r.piece, r.start = piece, r.offset
	return nil
}

// Seek reads nothing.
func (r *Reader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += r.offset
	case io.SeekEnd:
		offset += r.size
	default:
		return 0, xerrors.Errorf("invalid whence %d", whence)
	}
	if offset < 0 {
		return 0, xerrors.New("negative position")
	}
	r.offset = offset
	return offset, nil
}

// Err returns the error that ended the reads. http.ServeContent hides it.
func (r *Reader) Err() error {
	return r.err
}
