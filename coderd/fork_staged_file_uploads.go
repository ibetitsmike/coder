package coderd

// This file is fork code: it serves the staged chat attachments of the
// fork-staged-attachments experiment.

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatfiles"
	"github.com/coder/coder/v2/codersdk"
)

// @Summary Stage a chat attachment
// @ID stage-a-chat-attachment
// @Description Holds a file for the chat until the chat has a workspace. The organization staged file policy limits its size and media type, and the request must declare its Content-Length. A request with the Coder-Fork-Upload-Id of a stored file returns that file with 200 and ignores the body. It fails with 409 when the upload ID was canceled, belongs to another file, or another request still receives its bytes.
// @Security CoderSessionToken
// @Accept */*
// @Tags Chats
// @Produce json
// @Param chat path string true "Chat ID" format(uuid)
// @Param Content-Disposition header string true "Filename of the file (attachment; filename=...)"
// @Param Coder-Fork-Upload-Id header string false "Client ID of the logical upload, kept across retries" format(uuid)
// @Param request body string true "Raw file binary data"
// @x-apidocgen {"rawBodyFile": "archive.zip"}
// @Success 200 {object} codersdk.ForkChatStagedFile
// @Success 201 {object} codersdk.ForkChatStagedFile
// @Failure 400 {object} codersdk.Response
// @Failure 403 {object} codersdk.Response
// @Failure 409 {object} codersdk.Response
// @Failure 411 {object} codersdk.Response
// @Failure 413 {object} codersdk.Response
// @Failure 415 {object} codersdk.Response
// @Router /api/v2/chats/fork/{chat}/staged-files [post]
func (api *API) postForkChatStagedFile(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat := httpmw.ChatParam(r)

	if r.ContentLength < 0 {
		httpapi.Write(ctx, rw, http.StatusLengthRequired, codersdk.Response{
			Message: "Content-Length is required.",
			Detail:  "A staged attachment reserves its size before the upload starts.",
		})
		return
	}
	filename := chatFilenameFromContentDisposition(r.Header.Get("Content-Disposition"))
	name, err := chatfiles.SanitizeWorkspaceUploadName(filename)
	if err != nil {
		if strings.TrimSpace(filename) == "" {
			httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
				Message: chatWorkspaceUploadMissingFilenameMessage,
				Detail:  "Provide a filename via the Content-Disposition header.",
			})
			return
		}
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message: chatWorkspaceUploadUnusableFilenameMessage,
			Detail:  "The provided filename has no safe characters left after sanitization or is a reserved device name.",
		})
		return
	}
	contentType, err := chatfiles.ParseBaseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		contentType = "application/octet-stream"
	}

	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	var (
		file     forkdb.ChatStagedFile
		existing bool
	)
	if raw := r.Header.Get(codersdk.ForkStagedFileUploadIDHeader); raw != "" {
		uploadID, parseErr := uuid.Parse(raw)
		if parseErr != nil {
			httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
				Message: "Invalid upload ID.",
				Detail:  parseErr.Error(),
			})
			return
		}
		file, existing, err = chatd.ReserveStagedFileUpload(ctx, api.Database, chat.ID, uploadID, name, contentType, r.ContentLength)
		if msg, ok := forkStagedFileUploadConflict(err); ok {
			httpapi.Write(ctx, rw, http.StatusConflict, codersdk.Response{Message: msg})
			return
		}
	} else {
		file, err = chatd.ReserveStagedFile(ctx, api.Database, chat.ID, name, contentType, r.ContentLength)
	}
	if err != nil {
		var policyErr *chatd.StagedFilePolicyError
		if errors.As(err, &policyErr) {
			httpapi.Write(ctx, rw, forkStagedFilePolicyStatus(policyErr.Reason), codersdk.Response{
				Message: policyErr.Message,
				Detail:  policyErr.Reason,
			})
			return
		}
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error reserving staged attachment.",
			Detail:  err.Error(),
		})
		return
	}
	if existing {
		// A retry of an upload that the first request stored.
		httpapi.Write(ctx, rw, http.StatusOK, forkChatStagedFile(file))
		return
	}
	staged, err := chatd.WriteStagedFile(ctx, fdb, file, r.Body)
	switch {
	case errors.Is(err, chatd.ErrStagedFileBody):
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message: "The upload does not match its Content-Length.",
			Detail:  err.Error(),
		})
		return
	case errors.Is(err, chatd.ErrStagedFileGone):
		httpapi.Write(ctx, rw, http.StatusConflict, codersdk.Response{
			Message: "The staged attachment was canceled or expired during the upload.",
		})
		return
	case err != nil:
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error storing staged attachment.",
			Detail:  err.Error(),
		})
		return
	}
	httpapi.Write(ctx, rw, http.StatusCreated, forkChatStagedFile(staged))
}

func forkStagedFilePolicyStatus(reason string) int {
	switch reason {
	case chatd.StagedFileReasonMediaType:
		return http.StatusUnsupportedMediaType
	case chatd.StagedFileReasonChatFiles:
		return http.StatusConflict
	default:
		return http.StatusRequestEntityTooLarge
	}
}

// @Summary List staged chat attachments
// @ID list-staged-chat-attachments
// @Description Lists the chat's staged attachments with their state, received bytes, any error and delivered path, so a client can show progress after a reload.
// @Security CoderSessionToken
// @Tags Chats
// @Produce json
// @Param chat path string true "Chat ID" format(uuid)
// @Success 200 {array} codersdk.ForkChatStagedFile
// @Router /api/v2/chats/fork/{chat}/staged-files [get]
func (api *API) listForkChatStagedFiles(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat := httpmw.ChatParam(r)
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	rows, err := fdb.ListChatStagedFiles(ctx, chat.ID)
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error listing staged attachments.",
			Detail:  err.Error(),
		})
		return
	}
	files := make([]codersdk.ForkChatStagedFile, 0, len(rows))
	for _, row := range rows {
		files = append(files, forkChatStagedFile(row))
	}
	httpapi.Write(ctx, rw, http.StatusOK, files)
}

// @Summary Delete a staged chat attachment
// @ID delete-a-staged-chat-attachment
// @Description Cancels a staged attachment and releases its bytes. A file that is being delivered cannot be deleted.
// @Security CoderSessionToken
// @Tags Chats
// @Param chat path string true "Chat ID" format(uuid)
// @Param stagedFile path string true "Staged file ID" format(uuid)
// @Success 204
// @Failure 400 {object} codersdk.Response
// @Failure 403 {object} codersdk.Response
// @Failure 404 {object} codersdk.Response
// @Failure 409 {object} codersdk.Response
// @Router /api/v2/chats/fork/{chat}/staged-files/{stagedFile} [delete]
func (api *API) deleteForkChatStagedFile(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat := httpmw.ChatParam(r)
	fileID, ok := httpmw.ParseUUIDParam(rw, r, "stagedFile")
	if !ok {
		return
	}
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	deleted, err := chatd.DeleteStagedFile(ctx, api.Database, chat.ID, fileID)
	if err != nil {
		if httpapi.Is404Error(err) {
			httpapi.ResourceNotFound(rw)
			return
		}
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error deleting staged attachment.",
			Detail:  err.Error(),
		})
		return
	}
	if deleted > 0 {
		rw.WriteHeader(http.StatusNoContent)
		return
	}
	// The delete skips a file that a delivery holds. Tell that apart from
	// a file that does not exist.
	file, err := fdb.GetChatStagedFile(ctx, forkdb.GetChatStagedFileParams{ID: fileID, ChatID: chat.ID})
	if errors.Is(err, sql.ErrNoRows) {
		httpapi.ResourceNotFound(rw)
		return
	}
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error fetching staged attachment.",
			Detail:  err.Error(),
		})
		return
	}
	httpapi.Write(ctx, rw, http.StatusConflict, codersdk.Response{
		Message: "The staged attachment is being delivered to the workspace.",
		Detail:  "state: " + file.State,
	})
}

// @Summary Retry the delivery of a staged chat attachment
// @ID retry-the-delivery-of-a-staged-chat-attachment
// @Description Returns a staged attachment whose delivery failed to the files that wait for delivery. The deliverer checks the chat binding and the access of the owner again before it copies the file.
// @Security CoderSessionToken
// @Tags Chats
// @Produce json
// @Param chat path string true "Chat ID" format(uuid)
// @Param stagedFile path string true "Staged file ID" format(uuid)
// @Success 200 {object} codersdk.ForkChatStagedFile
// @Failure 400 {object} codersdk.Response
// @Failure 403 {object} codersdk.Response
// @Failure 404 {object} codersdk.Response
// @Failure 409 {object} codersdk.Response
// @Router /api/v2/chats/fork/{chat}/staged-files/{stagedFile}/retry [post]
func (api *API) retryForkChatStagedFile(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat := httpmw.ChatParam(r)
	fileID, ok := httpmw.ParseUUIDParam(rw, r, "stagedFile")
	if !ok {
		return
	}
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	file, err := fdb.RetryChatStagedFile(ctx, forkdb.RetryChatStagedFileParams{ID: fileID, ChatID: chat.ID})
	if err == nil {
		httpapi.Write(ctx, rw, http.StatusOK, forkChatStagedFile(file))
		return
	}
	if httpapi.Is404Error(err) && !errors.Is(err, sql.ErrNoRows) {
		httpapi.ResourceNotFound(rw)
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error retrying staged attachment.",
			Detail:  err.Error(),
		})
		return
	}
	file, err = fdb.GetChatStagedFile(ctx, forkdb.GetChatStagedFileParams{ID: fileID, ChatID: chat.ID})
	if errors.Is(err, sql.ErrNoRows) {
		httpapi.ResourceNotFound(rw)
		return
	}
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error fetching staged attachment.",
			Detail:  err.Error(),
		})
		return
	}
	msg := "Only a staged attachment whose delivery failed can be retried."
	if file.State == string(codersdk.ForkChatStagedFileStateFailed) {
		msg = "The chat now uses another workspace. Upload the file again."
		if !file.ExpiresAt.After(dbtime.Now()) {
			msg = "The staged attachment expired. Upload the file again."
		}
	}
	httpapi.Write(ctx, rw, http.StatusConflict, codersdk.Response{
		Message: msg,
		Detail:  "state: " + file.State,
	})
}

func forkStagedFileUploadConflict(err error) (string, bool) {
	switch {
	case errors.Is(err, chatd.ErrStagedFileUploadCanceled):
		return "The upload was canceled.", true
	case errors.Is(err, chatd.ErrStagedFileUploadInProgress):
		return "Another request is still uploading this file.", true
	case errors.Is(err, chatd.ErrStagedFileUploadMismatch):
		return "The upload ID belongs to another file.", true
	case errors.Is(err, chatd.ErrStagedFileUploadSent):
		return "The upload was already sent in a message.", true
	default:
		return "", false
	}
}

// @Summary Cancel a staged chat attachment upload
// @ID cancel-a-staged-chat-attachment-upload
// @Description Ends the upload with the client upload ID. It deletes the file that the upload stored and makes later requests with the ID fail, also when the cancel arrives first. A file that a message holds stays, with 409. A delete by file ID does not end the upload ID.
// @Security CoderSessionToken
// @Tags Chats
// @Param chat path string true "Chat ID" format(uuid)
// @Param uploadID path string true "Upload ID" format(uuid)
// @Success 204
// @Failure 400 {object} codersdk.Response
// @Failure 403 {object} codersdk.Response
// @Failure 409 {object} codersdk.Response
// @Router /api/v2/chats/fork/{chat}/staged-files/uploads/{uploadID} [delete]
func (api *API) cancelForkChatStagedFileUpload(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat := httpmw.ChatParam(r)
	uploadID, ok := httpmw.ParseUUIDParam(rw, r, "uploadID")
	if !ok {
		return
	}
	err := chatd.CancelStagedFileUpload(ctx, api.Database, chat.ID, uploadID)
	if msg, ok := forkStagedFileUploadConflict(err); ok {
		httpapi.Write(ctx, rw, http.StatusConflict, codersdk.Response{Message: msg})
		return
	}
	if err != nil {
		if httpapi.Is404Error(err) {
			httpapi.ResourceNotFound(rw)
			return
		}
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error canceling staged attachment upload.",
			Detail:  err.Error(),
		})
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

func forkChatStagedFile(row forkdb.ChatStagedFile) codersdk.ForkChatStagedFile {
	var uploadID *uuid.UUID
	if row.UploadID.Valid {
		uploadID = &row.UploadID.UUID
	}
	return codersdk.ForkChatStagedFile{
		ID:            row.ID,
		ChatID:        row.ChatID,
		UploadID:      uploadID,
		Name:          row.Name,
		MediaType:     row.MediaType,
		SizeBytes:     row.SizeBytes,
		ReceivedBytes: row.ReceivedBytes,
		State:         codersdk.ForkChatStagedFileState(row.State),
		Error:         row.Error,
		DeliveredPath: row.DeliveredPath,
		CreatedAt:     row.CreatedAt,
		ExpiresAt:     row.ExpiresAt,
	}
}
