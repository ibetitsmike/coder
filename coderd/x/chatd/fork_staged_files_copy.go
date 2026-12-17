package chatd

// This file is fork code: it copies one staged file of the
// fork-staged-attachments experiment to a workspace agent, and keeps the
// delivery lease of the file while it does.
//
// The copy goes through the chat upload endpoint of the agent. It writes a
// temporary file and publishes it under a name that no file holds yet, with
// a suffix when the name is taken, so a copy never replaces a file of the
// workspace: not one the user edited, and not one of another attempt.
//
// The name holds the ID of the staged file. When an attempt ends without a
// known result, the next attempt first reads that name. It adopts the file
// there only when its size and SHA-256 equal the upload, and otherwise
// copies again under a new name. An attempt that lost its lease and lands
// late adds a second file, and only the attempt that holds the lease may
// publish a path.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatfiles"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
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
	errStagedFileLeaseLost  = xerrors.New("the delivery lease of the file ended")
	errStagedFileCorrupt    = xerrors.New("the stored bytes of the file do not match the upload")
	errStagedFileIncomplete = xerrors.New("the workspace agent did not read the whole file")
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

// copyStagedFile copies the bytes of file to the workspace of agentID and
// returns the path the agent kept them at.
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
	name, err := stagedFileUploadName(file)
	if err != nil {
		return "", xerrors.Errorf("name the staged file: %w", err)
	}
	home, err := chattool.ResolveWorkspaceHome(ctx, conn)
	if err != nil {
		return "", err
	}
	// The agent writes uploads of the chat here. The lookup reads in it
	// and a returned path must lie in it.
	uploadDir := chatfiles.WorkspaceUploadDir(home, file.ChatID.String())
	// Attempts counts claims, so a second claim follows an attempt whose
	// copy may have landed.
	if file.Attempts > 1 {
		dest, found, err := findStagedFileCopy(ctx, conn, file, uploadDir, name)
		if err != nil || found {
			return dest, err
		}
	}
	return uploadStagedFile(ctx, fdb, conn, file, uploadDir, name)
}

// stagedFileCollisionSuffixBytes is the longest suffix the agent adds to a
// taken name: "_1000", after its last collision attempt.
const stagedFileCollisionSuffixBytes = len("_1000")

// stagedFileUploadName returns the name of the upload of file: its ID, a
// dash and its name, shortened so that the agent never cuts the name to
// fit a collision suffix within the limit of the file system. The ID comes
// first, so every copy of the file keeps it. The agent shortens the name of
// its temporary file on its own.
func stagedFileUploadName(file forkdb.ChatStagedFile) (string, error) {
	name, err := chatfiles.SanitizeWorkspaceUploadName(file.Name)
	if err != nil {
		return "", err
	}
	prefix := file.ID.String() + "-"
	budget := chatfiles.MaxWorkspaceUploadFileNameBytes - stagedFileCollisionSuffixBytes - len(prefix)
	if len(name) > budget {
		ext := path.Ext(name)
		if len(ext) > budget/2 {
			ext = ""
		}
		stem := strings.TrimSuffix(name, ext)
		cut := budget - len(ext)
		for cut > 0 && !utf8.RuneStart(stem[cut]) {
			cut--
		}
		name = stem[:cut] + ext
	}
	return chatfiles.SanitizeWorkspaceUploadName(prefix + name)
}

// findStagedFileCopy reports the file at name in uploadDir when it holds
// the exact bytes of file. The agent reads it within uploadDir and refuses
// a symlinked directory or a name that leads out of it.
func findStagedFileCopy(ctx context.Context, conn workspacesdk.AgentConn, file forkdb.ChatStagedFile, uploadDir, name string) (string, bool, error) {
	rc, _, err := conn.ReadFileInRoot(ctx, uploadDir, name, 0, file.SizeBytes+1)
	if err != nil {
		// Only a missing name holds no earlier copy. Any other answer,
		// a refusal or a limit included, leaves the result unknown, so
		// the attempt ends before it writes and a later one looks again.
		var sdkErr *codersdk.Error
		if errors.As(err, &sdkErr) && sdkErr.StatusCode() == http.StatusNotFound {
			return "", false, nil
		}
		return "", false, xerrors.Errorf("look for an earlier copy: %w", err)
	}
	defer rc.Close()
	sum := sha256.New()
	n, err := io.Copy(sum, rc)
	if err != nil {
		return "", false, xerrors.Errorf("read an earlier copy: %w", err)
	}
	if n != file.SizeBytes || !bytes.Equal(sum.Sum(nil), file.Sha256) {
		return "", false, nil
	}
	return filepath.Join(uploadDir, name), true, nil
}

// uploadStagedFile streams the stored chunks of file to the agent through
// a pipe. The transport may read the body after the upload returned, so
// only the pipe is shared with it, and the result of the sender is read
// after the sender ended.
func uploadStagedFile(ctx context.Context, fdb forkdb.Store, conn workspacesdk.AgentConn, file forkdb.ChatStagedFile, uploadDir, name string) (string, error) {
	pr, pw := io.Pipe()
	var (
		wg               sync.WaitGroup
		srcErr, writeErr error
	)
	wg.Go(func() {
		srcErr, writeErr = sendStagedFile(ctx, fdb, file, pw)
		// The agent sees a failed body instead of an end, so it keeps
		// no part of a damaged file.
		_ = pw.CloseWithError(errors.Join(srcErr, writeErr))
	})
	resp, err := conn.UploadChatFile(ctx, workspacesdk.UploadChatFileRequest{
		ChatID: file.ChatID.String(),
		Name:   name,
		Body:   pr,
	})
	_ = pr.CloseWithError(errStagedFileIncomplete)
	wg.Wait()
	switch {
	case srcErr != nil:
		return "", srcErr
	case err != nil:
		return "", xerrors.Errorf("upload staged file to workspace: %w", err)
	case writeErr != nil:
		return "", xerrors.Errorf("%w: %w", errStagedFileIncomplete, writeErr)
	case resp.Size != file.SizeBytes:
		return "", xerrors.Errorf("%w: it kept %d of %d bytes", errStagedFileIncomplete, resp.Size, file.SizeBytes)
	case !stagedFileUploadPathValid(file, uploadDir, resp):
		return "", xerrors.Errorf("the workspace agent returned an unexpected path %q", resp.Path)
	}
	return resp.Path, nil
}

// stagedFileUploadPathValid reports whether resp names a file of uploadDir
// whose name is a clean name that starts with the ID of file, as the name
// of the upload and each of its collision variants do.
func stagedFileUploadPathValid(file forkdb.ChatStagedFile, uploadDir string, resp workspacesdk.AgentUploadChatFileResponse) bool {
	clean, err := chatfiles.SanitizeWorkspaceUploadName(resp.Name)
	return err == nil && clean == resp.Name &&
		strings.HasPrefix(resp.Name, file.ID.String()+"-") &&
		resp.Path == filepath.Join(uploadDir, resp.Name)
}

// sendStagedFile writes the stored chunks of file to w in order. srcErr
// reports a missing chunk, bytes that do not match the hash of the upload
// or a failed read of the database. writeErr reports that the reader went
// away.
func sendStagedFile(ctx context.Context, fdb forkdb.Store, file forkdb.ChatStagedFile, w io.Writer) (srcErr, writeErr error) {
	sum := sha256.New()
	var read int64
	for seq := int32(0); read < file.SizeBytes; seq++ {
		chunk, err := fdb.GetChatStagedFileChunk(ctx, forkdb.GetChatStagedFileChunkParams{
			StagedFileID: file.ID,
			ChatID:       file.ChatID,
			Seq:          seq,
		})
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return xerrors.Errorf("chunk %d is missing: %w", seq, errStagedFileCorrupt), nil
		case err != nil:
			return xerrors.Errorf("read staged file chunk %d: %w", seq, err), nil
		case len(chunk) == 0 || read+int64(len(chunk)) > file.SizeBytes:
			return xerrors.Errorf("chunk %d has the wrong size: %w", seq, errStagedFileCorrupt), nil
		}
		_, _ = sum.Write(chunk)
		read += int64(len(chunk))
		// The last chunk is held back until the hash matched, so the
		// agent never receives the whole of a damaged file.
		if read == file.SizeBytes && !bytes.Equal(sum.Sum(nil), file.Sha256) {
			return xerrors.Errorf("hash mismatch: %w", errStagedFileCorrupt), nil
		}
		if _, err := w.Write(chunk); err != nil {
			return nil, err
		}
	}
	return nil, nil
}
