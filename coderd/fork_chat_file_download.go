package coderd

// This file is fork code: the chat file downloads read a file over
// codersdk.MaxChatFileSizeBytes in pieces instead of loading it.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/forkchatfiles"
	"github.com/coder/coder/v2/codersdk"
)

// forkChatFileDownload is a chat file with a reader of its content. Data is
// empty for a large file, so use size and content instead.
type forkChatFileDownload struct {
	database.ChatFile
	size    int64
	content io.ReadSeeker
	logger  slog.Logger
}

// forkChatFileForDownload stands in for GetChatFileByID in the download
// handlers. It returns the same errors. A large file is read later, with ctx.
func (api *API) forkChatFileForDownload(ctx context.Context, id uuid.UUID) (forkChatFileDownload, error) {
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		return forkChatFileDownload{}, xerrors.Errorf("fork queries: %w", err)
	}
	info, err := fdb.GetChatFileInfo(ctx, id)
	if err != nil {
		return forkChatFileDownload{}, err
	}
	if info.SizeBytes <= codersdk.MaxChatFileSizeBytes {
		file, err := api.Database.GetChatFileByID(ctx, id)
		return forkChatFileDownload{ChatFile: file, size: int64(len(file.Data)), content: bytes.NewReader(file.Data)}, err
	}
	reader, err := forkchatfiles.NewReader(ctx, api.Database, info)
	return forkChatFileDownload{
		ChatFile: database.ChatFile{
			ID: info.ID, OwnerID: info.OwnerID, OrganizationID: info.OrganizationID,
			CreatedAt: info.CreatedAt, Name: info.Name, Mimetype: info.Mimetype,
		},
		size: info.SizeBytes, content: reader, logger: api.Logger,
	}, err
}

func (f forkChatFileDownload) sha256() (string, error) {
	digest := sha256.New()
	if _, err := io.Copy(digest, f.content); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// serveContent answers with the content. When a read fails, it returns before
// it wrote the Content-Length that http.ServeContent announced, so the server
// breaks the connection and the client does not take the part for the file.
func (f forkChatFileDownload) serveContent(rw http.ResponseWriter, r *http.Request) {
	http.ServeContent(rw, r, "", f.CreatedAt, f.content)
	if reader, ok := f.content.(*forkchatfiles.Reader); ok && reader.Err() != nil && r.Context().Err() == nil {
		f.logger.Warn(r.Context(), "chat file download broke off", slog.F("file_id", f.ID), slog.Error(reader.Err()))
	}
}
