package chatd

// This file is fork code: it copies one staged file of the
// fork-staged-attachments experiment to a workspace agent, and keeps the
// delivery lease of the file while it does.
//
// The path holds the ID of the file, so a later attempt after an attempt
// whose result is unknown writes the same path again with the same bytes.
// The agent writes a temporary file and renames it, so the path never holds
// a partial file.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"hash"
	"io"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatfiles"
)

const (
	// stagedFileLeaseSeconds is how long a claimed file is left to its
	// attempt before another replica may claim it.
	stagedFileLeaseSeconds = 60
	// stagedFileLeaseRenewInterval is how often an attempt extends its
	// lease while it copies the file.
	stagedFileLeaseRenewInterval = 20 * time.Second
)

var (
	errStagedFileLeaseLost = xerrors.New("the delivery lease of the file ended")
	errStagedFileCorrupt   = xerrors.New("the stored bytes of the file do not match the upload")
)

// renewStagedFileLease extends the lease of file until the returned stop
// is called. When a renewal fails it cancels ctx with
// errStagedFileLeaseLost, so the attempt stops writing.
func (p *Server) renewStagedFileLease(ctx context.Context, fdb forkdb.Store, file forkdb.ChatStagedFile, cancel context.CancelCauseFunc) (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := p.clock.NewTicker(stagedFileLeaseRenewInterval, "chatd", "staged-files", "renew")
		defer ticker.Stop("chatd", "staged-files", "renew")
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			rows, err := fdb.RenewChatStagedFileLease(ctx, forkdb.RenewChatStagedFileLeaseParams{
				LeaseSeconds: stagedFileLeaseSeconds,
				ID:           file.ID,
				ChatID:       file.ChatID,
				AttemptID:    file.AttemptID.UUID,
			})
			if ctx.Err() != nil {
				return
			}
			if err != nil || rows == 0 {
				cancel(errStagedFileLeaseLost)
				return
			}
		}
	})
	return func() {
		close(done)
		wg.Wait()
	}
}

// copyStagedFile writes the bytes of file to its path in the workspace of
// agentID and returns the path.
func (p *Server) copyStagedFile(ctx context.Context, fdb forkdb.Store, agentID uuid.UUID, file forkdb.ChatStagedFile) (string, error) {
	if p.agentConnFn == nil {
		return "", xerrors.New("workspace agent connections are not available")
	}
	// A dial to an offline agent waits until its context ends.
	dialCtx, cancelDial := context.WithTimeout(ctx, p.dialTimeout)
	defer cancelDial()
	conn, release, err := p.agentConnFn(dialCtx, agentID)
	if err != nil {
		return "", xerrors.Errorf("connect to workspace agent: %w", err)
	}
	defer release()
	home, err := chattool.ResolveWorkspaceHome(ctx, conn)
	if err != nil {
		return "", err
	}
	// The ID keeps the path apart from every other upload, so a retry
	// replaces only what an earlier attempt of this file wrote.
	name, err := chatfiles.SanitizeWorkspaceUploadName(file.ID.String() + "-" + file.Name)
	if err != nil {
		return "", xerrors.Errorf("name the staged file: %w", err)
	}
	path := filepath.Join(chatfiles.WorkspaceUploadDir(home, file.ChatID.String()), name)
	body := &stagedFileReader{ctx: ctx, fdb: fdb, file: file, hash: sha256.New()}
	if err := conn.WriteFile(ctx, path, body); err != nil {
		if body.err != nil {
			return "", body.err
		}
		return "", xerrors.Errorf("write staged file to workspace: %w", err)
	}
	if !body.done {
		return "", xerrors.New("the workspace agent did not read the whole file")
	}
	return path, nil
}

// stagedFileReader reads the stored chunks of file in order. It fails
// instead of ending when a chunk is missing or the bytes do not match the
// hash of the upload, so the agent never keeps a damaged file.
type stagedFileReader struct {
	ctx  context.Context
	fdb  forkdb.Store
	file forkdb.ChatStagedFile
	hash hash.Hash
	seq  int32
	read int64
	buf  []byte
	err  error
	done bool
}

func (r *stagedFileReader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	for len(r.buf) == 0 {
		if r.read == r.file.SizeBytes {
			if !bytes.Equal(r.hash.Sum(nil), r.file.Sha256) {
				r.err = xerrors.Errorf("hash mismatch: %w", errStagedFileCorrupt)
				return 0, r.err
			}
			r.done = true
			return 0, io.EOF
		}
		chunk, err := r.fdb.GetChatStagedFileChunk(r.ctx, forkdb.GetChatStagedFileChunkParams{
			StagedFileID: r.file.ID,
			ChatID:       r.file.ChatID,
			Seq:          r.seq,
		})
		switch {
		case errors.Is(err, sql.ErrNoRows):
			r.err = xerrors.Errorf("chunk %d is missing: %w", r.seq, errStagedFileCorrupt)
		case err != nil:
			r.err = xerrors.Errorf("read staged file chunk %d: %w", r.seq, err)
		case len(chunk) == 0 || r.read+int64(len(chunk)) > r.file.SizeBytes:
			r.err = xerrors.Errorf("chunk %d has the wrong size: %w", r.seq, errStagedFileCorrupt)
		}
		if r.err != nil {
			return 0, r.err
		}
		_, _ = r.hash.Write(chunk)
		r.seq++
		r.read += int64(len(chunk))
		r.buf = chunk
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}
