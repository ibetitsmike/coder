package chatd

// This file is fork code: it streams the bytes of a reserved staged file
// of the fork-staged-attachments experiment into the database.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
	"time"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// StagedFileChunkBytes is the most bytes that one stored chunk holds.
const StagedFileChunkBytes = 1 << 20

// stagedFileCleanupTimeout bounds the release of a failed upload, which
// runs after the request context may be gone.
const stagedFileCleanupTimeout = 30 * time.Second

var (
	// ErrStagedFileBody is a body that does not hold exactly the reserved
	// size.
	ErrStagedFileBody = xerrors.New("the body does not match the declared size")
	// ErrStagedFileGone is an upload that was canceled or expired while
	// its bytes arrived.
	ErrStagedFileGone = xerrors.New("the staged upload is no longer in progress")
)

// WriteStagedFile streams body into file, a reservation that
// ReserveStagedFile returned, and marks it staged. body must hold exactly
// file.SizeBytes bytes.
//
// On any failure it deletes the file, which releases its bytes, and returns
// the error. It never retries a chunk: an append whose result is unknown
// fails the upload, and the client starts a new one.
func WriteStagedFile(ctx context.Context, fdb forkdb.Store, file forkdb.ChatStagedFile, body io.Reader) (_ forkdb.ChatStagedFile, err error) {
	defer func() {
		if err == nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stagedFileCleanupTimeout)
		defer cancel()
		if _, delErr := fdb.DeleteChatStagedFile(cleanupCtx, forkdb.DeleteChatStagedFileParams{ID: file.ID, ChatID: file.ChatID}); delErr != nil {
			err = errors.Join(err, xerrors.Errorf("release staged file %s: %w", file.ID, delErr))
		}
	}()

	hash := sha256.New()
	buf := make([]byte, min(file.SizeBytes, StagedFileChunkBytes))
	for received := int64(0); received < file.SizeBytes; {
		chunk := buf[:min(file.SizeBytes-received, int64(len(buf)))]
		if _, err := io.ReadFull(body, chunk); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return forkdb.ChatStagedFile{}, xerrors.Errorf("body ended near byte %d of %d: %w", received, file.SizeBytes, ErrStagedFileBody)
			}
			return forkdb.ChatStagedFile{}, xerrors.Errorf("read body: %w", err)
		}
		// The request that reserved the file is its only writer, and it
		// appends one chunk at a time, so the query numbers chunks in
		// order. No API appends to an upload that another request
		// started.
		rows, err := fdb.InsertChatStagedFileChunk(ctx, forkdb.InsertChatStagedFileChunkParams{
			Data:         chunk,
			StagedFileID: file.ID,
			ChatID:       file.ChatID,
		})
		if err != nil {
			return forkdb.ChatStagedFile{}, xerrors.Errorf("append staged file chunk: %w", err)
		}
		if rows == 0 {
			return forkdb.ChatStagedFile{}, ErrStagedFileGone
		}
		_, _ = hash.Write(chunk)
		received += int64(len(chunk))
	}
	var extra [1]byte
	if n, err := io.ReadFull(body, extra[:]); n > 0 {
		return forkdb.ChatStagedFile{}, xerrors.Errorf("body is longer than %d bytes: %w", file.SizeBytes, ErrStagedFileBody)
	} else if !errors.Is(err, io.EOF) {
		return forkdb.ChatStagedFile{}, xerrors.Errorf("read body end: %w", err)
	}

	staged, err := fdb.FinishChatStagedFileUpload(ctx, forkdb.FinishChatStagedFileUploadParams{
		Sha256: hash.Sum(nil),
		ID:     file.ID,
		ChatID: file.ChatID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return forkdb.ChatStagedFile{}, ErrStagedFileGone
	}
	if err != nil {
		return forkdb.ChatStagedFile{}, xerrors.Errorf("finish staged file upload: %w", err)
	}
	return staged, nil
}
