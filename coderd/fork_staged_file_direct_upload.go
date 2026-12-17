package coderd

// This file is fork code: with the fork-staged-attachments experiment on, the
// staged file policy of the organization also limits the media type and size
// of a direct upload into the chat's workspace.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
)

var errForkDirectUploadTooLarge = xerrors.New("upload exceeds the staged file size limit")

// forkDirectUploadBody fails the read that takes the body past limit, so the
// agent sees a broken stream and keeps no partial file.
type forkDirectUploadBody struct {
	io.ReadCloser
	limit     int64
	remaining int64
	exceeded  atomic.Bool
}

func (b *forkDirectUploadBody) Read(p []byte) (int, error) {
	if int64(len(p)) > b.remaining+1 {
		p = p[:b.remaining+1]
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	if b.remaining < 0 {
		b.exceeded.Store(true)
		return 0, errForkDirectUploadTooLarge
	}
	return n, err
}

// forkLimitDirectUpload rejects a direct upload whose media type or declared
// size the policy refuses, and limits a body of unknown size. It reports
// whether the upload may go on.
func (api *API) forkLimitDirectUpload(rw http.ResponseWriter, r *http.Request, chat database.Chat, mediaType string) bool {
	if !api.Experiments.Enabled(codersdk.ExperimentForkStagedAttachments) {
		return true
	}
	ctx := r.Context()
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return false
	}
	p, err := chatd.OrganizationStagedFilePolicy(ctx, fdb, chat.OrganizationID)
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error fetching the staged file policy.",
			Detail:  err.Error(),
		})
		return false
	}
	if !chatd.StagedMediaTypeAllowed(p, mediaType) {
		httpapi.Write(ctx, rw, http.StatusUnsupportedMediaType, codersdk.Response{
			Message: fmt.Sprintf("The organization does not allow attachments of type %s.", mediaType),
			Detail:  chatd.StagedFileReasonMediaType,
		})
		return false
	}
	if r.ContentLength > p.MaxFileBytes {
		forkWriteDirectUploadTooLarge(ctx, rw, p.MaxFileBytes)
		return false
	}
	r.Body = &forkDirectUploadBody{ReadCloser: r.Body, limit: p.MaxFileBytes, remaining: p.MaxFileBytes}
	return true
}

// forkWriteWorkspaceAgentUploadError answers 413 when the upload failed
// because its body passed the size limit.
func forkWriteWorkspaceAgentUploadError(ctx context.Context, rw http.ResponseWriter, r *http.Request, err error) {
	if body, ok := r.Body.(*forkDirectUploadBody); ok && body.exceeded.Load() {
		forkWriteDirectUploadTooLarge(ctx, rw, body.limit)
		return
	}
	writeWorkspaceAgentUploadError(ctx, rw, err)
}

func forkWriteDirectUploadTooLarge(ctx context.Context, rw http.ResponseWriter, limit int64) {
	httpapi.Write(ctx, rw, http.StatusRequestEntityTooLarge, codersdk.Response{
		Message: fmt.Sprintf("The attachment is larger than the limit of %d bytes.", limit),
		Detail:  chatd.StagedFileReasonFileTooLarge,
	})
}
