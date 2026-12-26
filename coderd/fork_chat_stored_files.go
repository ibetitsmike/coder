package coderd

// This file is fork code: with the fork-chat-stored-files experiment, the chat
// file upload also accepts files that the model cannot read. They stay in
// chat_files, and chatfiles.IsStoredOnly tells them from the other files.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatfiles"
	"github.com/coder/coder/v2/codersdk"
)

const (
	forkChatOperationalSettingStoredFileMaxBytes chatOperationalSetting = "agents_chat_stored_file_max_bytes"

	// forkMaxLargeChatUploads bounds the memory of uploads over
	// codersdk.MaxChatFileSizeBytes: each one is held in memory until it is
	// in the database.
	forkMaxLargeChatUploads = 2
	// forkLargeChatUploadTimeout keeps a stalled client from holding one of
	// the few large uploads.
	forkLargeChatUploadTimeout = 10 * time.Minute
)

// forkPostStoredChatFile stores the upload when only the experiment allows it,
// and reports whether it wrote the response. Otherwise it leaves the request
// to postChatFile with its body unread or put back. The bytes decide the type,
// so a readable file stays readable when its client declares another type.
func (api *API) forkPostStoredChatFile(rw http.ResponseWriter, r *http.Request, orgID uuid.UUID) bool {
	if !api.Experiments.Enabled(codersdk.ExperimentForkChatStoredFiles) {
		return false
	}
	ctx := r.Context()
	filename := chatfiles.NormalizeStoredFileName(chatFilenameFromContentDisposition(r.Header.Get("Content-Disposition")))
	if filename == "" {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message: "Filename is required.",
			Detail:  "Provide a filename in the Content-Disposition header.",
		})
		return true
	}
	maxBytes, err := api.forkStoredFileMaxBytes(ctx)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return true
	}

	declared := "application/octet-stream"
	if header := r.Header.Get("Content-Type"); header != "" {
		declared = chatfiles.BaseMediaType(header)
	}
	unknown := declared == "application/octet-stream"
	readable := chatfiles.IsAllowedPromptInputMediaType(declared)
	// A file that may turn out readable keeps at least the normal limit.
	limit := maxBytes
	if unknown || readable {
		limit = max(limit, codersdk.MaxChatFileSizeBytes)
	}
	tooLarge := func(limit int64) {
		httpapi.RecordRequestBodyLimit(ctx, limit)
		httpapi.Write(ctx, rw, http.StatusRequestEntityTooLarge, codersdk.Response{
			Message: "File too large.",
			Detail:  fmt.Sprintf("Maximum file size is %d bytes.", limit),
		})
	}

	// Content-Length is only a hint for the buffer size. The reader counts.
	body := http.MaxBytesReader(rw, r.Body, limit)
	data, err := io.ReadAll(io.LimitReader(body, codersdk.MaxChatFileSizeBytes+1))
	if err == nil && len(data) > codersdk.MaxChatFileSizeBytes {
		defer api.forkLargeChatUploads.Add(-1)
		if api.forkLargeChatUploads.Add(1) > forkMaxLargeChatUploads {
			rw.Header().Set("Retry-After", "5")
			httpapi.Write(ctx, rw, http.StatusServiceUnavailable, codersdk.Response{
				Message: "Too many large file uploads are in progress.",
				Detail:  "Wait a few seconds and upload the file again.",
			})
			return true
		}
		conn := http.NewResponseController(rw)
		_ = conn.SetReadDeadline(time.Now().Add(forkLargeChatUploadTimeout))
		size := limit
		if r.ContentLength > 0 {
			size = min(size, r.ContentLength)
		}
		buf := bytes.NewBuffer(make([]byte, 0, size+bytes.MinRead))
		_, _ = buf.Write(data)
		_, err = buf.ReadFrom(body)
		data = buf.Bytes()
		_ = conn.SetReadDeadline(time.Time{})
	}
	if tooLargeErr, ok := errors.AsType[*http.MaxBytesError](err); ok {
		tooLarge(tooLargeErr.Limit)
		return true
	}
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message: "Failed to read file from request.",
			Detail:  err.Error(),
		})
		return true
	}

	mediaType := chatfiles.ClassifyStoredMediaType(filename, data)
	if declared == "text/html" && mediaType == "text/plain" {
		// The classifier takes HTML for text, which is served inline.
		mediaType = declared
	}
	if len(data) <= codersdk.MaxChatFileSizeBytes && (readable || !chatfiles.IsStoredOnly(mediaType, int64(len(data)))) {
		if !readable {
			r.Header.Set("Content-Type", "application/octet-stream")
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		return false
	}
	if int64(len(data)) > maxBytes {
		tooLarge(maxBytes)
		return true
	}
	file, err := api.Database.InsertChatFile(ctx, database.InsertChatFileParams{
		OwnerID:        httpmw.APIKey(r).UserID,
		OrganizationID: orgID,
		Name:           filename,
		Mimetype:       mediaType,
		Data:           data,
	})
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Failed to save chat file.",
			Detail:  err.Error(),
		})
		return true
	}
	httpapi.Write(ctx, rw, http.StatusCreated, codersdk.UploadChatFileResponse{ID: file.ID, StoredFileSize: new(int64(len(data)))})
	return true
}

type forkStoredFilesKey struct{}

// forkStoredChatFilePart returns the message part of a stored-only file, or
// why the message cannot have it, before anything loads its bytes. Only its
// owner can send it, and only while the experiment is on. The part carries the
// size, so no later reader takes it for a file whose content it can load. Both
// results are nil for a file that the model can read, and for one that the
// caller cannot read or that does not exist, which the caller reports itself.
func forkStoredChatFilePart(ctx context.Context, db database.Store, id uuid.UUID, field string) (*codersdk.ChatMessagePart, *codersdk.Response) {
	fdb, err := forkdb.From(db)
	if err != nil {
		return nil, &codersdk.Response{Message: "Internal error.", Detail: err.Error()}
	}
	info, err := fdb.GetChatFileInfo(ctx, id)
	if httpapi.Is404Error(err) {
		return nil, nil
	}
	if err != nil {
		return nil, &codersdk.Response{Message: "Internal error.", Detail: fmt.Sprintf("Failed to retrieve file for %s.", field)}
	}
	if !chatfiles.IsStoredOnly(info.Mimetype, info.SizeBytes) {
		return nil, nil
	}
	on, _ := ctx.Value(forkStoredFilesKey{}).(bool)
	sender, _ := dbauthz.ActorFromContext(ctx)
	detail := "references a file of another user. You can only send a file of this type or size that you uploaded."
	switch {
	case on && info.OwnerID.String() == sender.ID:
		part := codersdk.ChatMessageFile(id, info.Mimetype, info.Name)
		part.StoredFileSize = &info.SizeBytes
		return &part, nil
	case on:
	case !chatfiles.IsAllowedPromptInputMediaType(info.Mimetype):
		detail = fmt.Sprintf("references a file type that cannot be used as prompt input. Allowed types: %s.", chatfiles.AllowedPromptInputMediaTypesString())
	default:
		detail = fmt.Sprintf("references a file of %d bytes, which is too large to be used as prompt input. Maximum size: %d bytes.", info.SizeBytes, codersdk.MaxChatFileSizeBytes)
	}
	return nil, &codersdk.Response{Message: "Invalid input part.", Detail: fmt.Sprintf("%s.file_id %s", field, detail)}
}

// forkAuthorizeWorkspaceUpload reports whether the actor of ctx may write a
// file into workspace. The direct upload and save_chat_file share it.
func (api *API) forkAuthorizeWorkspaceUpload(ctx context.Context, workspace database.Workspace) bool {
	return api.HTTPAuth.AuthorizeContext(ctx, policy.ActionSSH, workspace)
}

func (api *API) forkStoredFileMaxBytes(ctx context.Context) (int64, error) {
	//nolint:gocritic // Every user needs the limit, and only the system reads runtime config.
	raw, err := api.Database.GetRuntimeConfig(dbauthz.AsSystemRestricted(ctx), string(forkChatOperationalSettingStoredFileMaxBytes))
	if errors.Is(err, sql.ErrNoRows) {
		return codersdk.DefaultForkChatStoredFileMaxBytes, nil
	}
	if err != nil {
		return 0, xerrors.Errorf("get stored chat file maximum: %w", err)
	}
	maxBytes, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, xerrors.Errorf("parse stored chat file maximum: %w", err)
	}
	return min(maxBytes, codersdk.ForkChatStoredFileMaxBytesCeiling), nil
}

// @Summary Get stored chat files setting
// @Description Returns the maximum size of a chat file that the model cannot read: a file of another type, or one over 10 MiB.
// @Description The default is 50 MiB. Any authenticated user can read this setting.
// @ID get-stored-chat-files-setting
// @Security CoderSessionToken
// @Tags Chats
// @Produce json
// @Success 200 {object} codersdk.ForkChatStoredFilesConfig
// @Router /api/v2/chats/fork/config/stored-files [get]
func (api *API) forkChatStoredFilesConfig(rw http.ResponseWriter, r *http.Request) {
	maxBytes, err := api.forkStoredFileMaxBytes(r.Context())
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	httpapi.Write(r.Context(), rw, http.StatusOK, codersdk.ForkChatStoredFilesConfig{MaxBytes: maxBytes})
}

// @Summary Update stored chat files setting
// @Description Sets the maximum size of a chat file that the model cannot read, from 1 byte to 100 MiB.
// @Description Requires permission to update deployment configuration.
// @ID update-stored-chat-files-setting
// @Security CoderSessionToken
// @Tags Chats
// @Accept json
// @Param request body codersdk.ForkChatStoredFilesConfig true "Stored chat files setting. `max_bytes` is in bytes."
// @Success 204
// @Router /api/v2/chats/fork/config/stored-files [put]
func (api *API) putForkChatStoredFilesConfig(rw http.ResponseWriter, r *http.Request) {
	putChatOperationalSetting(api, rw, r, forkChatOperationalSettingStoredFileMaxBytes, "Failed to update the stored chat files setting.",
		func(ctx context.Context, req codersdk.ForkChatStoredFilesConfig) (string, func(database.Store) error, *codersdk.Response) {
			if req.MaxBytes < 1 || req.MaxBytes > codersdk.ForkChatStoredFileMaxBytesCeiling {
				return "", nil, &codersdk.Response{Message: fmt.Sprintf("max_bytes must be between 1 and %d.", codersdk.ForkChatStoredFileMaxBytesCeiling)}
			}
			value := strconv.FormatInt(req.MaxBytes, 10)
			return value, func(tx database.Store) error {
				//nolint:gocritic // The caller may update the deployment config, and only the system writes runtime config.
				return tx.UpsertRuntimeConfig(dbauthz.AsSystemRestricted(ctx), database.UpsertRuntimeConfigParams{
					Key: string(forkChatOperationalSettingStoredFileMaxBytes), Value: value,
				})
			}, nil
		})
}
