package coderd

// This file is fork code: it lists and answers the workspace attachment
// requests of the fork-workspace-reuse experiment.

import (
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

// @Summary List chat workspace attachment requests
// @ID list-chat-workspace-attachment-requests
// @Security CoderSessionToken
// @Tags Chats
// @Produce json
// @Param chat path string true "Chat ID" format(uuid)
// @Success 200 {array} codersdk.ForkChatWorkspaceAttachmentRequest
// @Router /api/v2/chats/fork/{chat}/workspace-attachments [get]
// @Description Lists the workspace attachment requests of a chat, oldest
// @Description first, with their status. Use it to show the user the
// @Description workspace a pending request names before they answer it.
func (api *API) forkChatWorkspaceAttachments(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat := httpmw.ChatParam(r)
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	rows, err := fdb.ListChatWorkspaceAttachmentRequests(ctx, forkdb.ListChatWorkspaceAttachmentRequestsParams{
		OrganizationID: chat.OrganizationID,
		ChatID:         chat.ID,
	})
	if err != nil {
		writeForkWorkspaceReuseError(rw, err)
		return
	}
	out := make([]codersdk.ForkChatWorkspaceAttachmentRequest, 0, len(rows))
	for _, row := range rows {
		out = append(out, forkWorkspaceAttachmentResponse(row))
	}
	httpapi.Write(ctx, rw, http.StatusOK, out)
}

// @Summary Answer chat workspace attachment request
// @ID answer-chat-workspace-attachment-request
// @Security CoderSessionToken
// @Tags Chats
// @Accept json
// @Produce json
// @Param chat path string true "Chat ID" format(uuid)
// @Param request body codersdk.ForkDecideWorkspaceAttachmentRequest true "Request body"
// @Success 200 {object} codersdk.ForkChatWorkspaceAttachmentRequest
// @Router /api/v2/chats/fork/{chat}/workspace-attachments [post]
// @Description Approves or declines a pending request. workspace_id must be
// @Description the workspace of the request. An approval attaches the
// @Description workspace only if it is still eligible and still matches the
// @Description request; otherwise the status is refused. The chat gets the
// @Description answer as a system message with no author, and continues.
// @Description An answer to a chat that is busy returns 409 and changes
// @Description nothing. Repeating an answer returns the stored outcome and
// @Description tells the chat nothing new.
func (api *API) decideForkChatWorkspaceAttachment(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat := httpmw.ChatParam(r)
	apiKey := httpmw.APIKey(r)
	// Only the chat owner can answer, as only they can send it messages.
	if maybeWriteChatError(ctx, rw, api.checkSendChatMessage(ctx, apiKey.UserID, chat)) {
		return
	}
	var req codersdk.ForkDecideWorkspaceAttachmentRequest
	if !httpapi.Read(ctx, rw, r, &req) {
		return
	}
	if strings.TrimSpace(req.ToolCallID) == "" {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message: "tool_call_id is required.",
		})
		return
	}
	if req.WorkspaceID == uuid.Nil {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message: "workspace_id is required.",
		})
		return
	}

	decision, err := api.chatDaemon.ForkDecideWorkspaceAttachment(ctx, chat, chattool.WorkspaceAttachmentAnswer{
		ToolCallID:  req.ToolCallID,
		WorkspaceID: req.WorkspaceID,
		Approve:     req.Approve,
	})
	switch {
	case errors.Is(err, chattool.ErrWorkspaceAttachmentNotPending):
		httpapi.Write(ctx, rw, http.StatusConflict, codersdk.Response{
			Message: "This attachment request was already answered or was replaced.",
		})
		return
	case errors.Is(err, chattool.ErrWorkspaceAttachmentMismatch):
		httpapi.Write(ctx, rw, http.StatusConflict, codersdk.Response{
			Message: "This answer names another workspace than the attachment request.",
		})
		return
	case errors.Is(err, chatstate.ErrForkChatNotIdle):
		httpapi.Write(ctx, rw, http.StatusConflict, codersdk.Response{
			Message: "The chat is busy. Answer the attachment request when it stops.",
		})
		return
	case err != nil:
		writeForkWorkspaceReuseError(rw, err)
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, forkWorkspaceAttachmentResponse(decision.Request))
}

func forkWorkspaceAttachmentResponse(row forkdb.ChatWorkspaceAttachmentRequest) codersdk.ForkChatWorkspaceAttachmentRequest {
	out := codersdk.ForkChatWorkspaceAttachmentRequest{
		ToolCallID:             row.ToolCallID,
		OrganizationID:         row.OrganizationID,
		WorkspaceID:            row.WorkspaceID,
		WorkspaceOwnerUsername: row.WorkspaceOwnerUsername,
		WorkspaceName:          row.WorkspaceName,
		TemplateName:           row.TemplateName,
		ConfirmationRequired:   row.ConfirmationRequired,
		Status:                 codersdk.ForkChatWorkspaceAttachmentStatus(row.Status),
		CreatedAt:              row.CreatedAt,
	}
	if row.DecidedAt.Valid {
		out.DecidedAt = &row.DecidedAt.Time
	}
	return out
}
