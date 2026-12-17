package coderd

// This file is fork code: it lists and answers the workspace attachment
// requests of the fork-workspace-reuse experiment.

import (
	"errors"
	"net/http"
	"strings"

	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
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
func (api *API) forkChatWorkspaceAttachments(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat := httpmw.ChatParam(r)
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	rows, err := fdb.ListChatWorkspaceAttachmentRequests(ctx, chat.ID)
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
// @Description Approves or declines a pending request. An approval attaches
// @Description the workspace only if it is still eligible and still matches
// @Description the request; otherwise the status is refused. The chat is
// @Description told the answer in a message. Repeating an answer returns
// @Description the stored outcome and tells the chat nothing new.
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

	decision, err := chattool.DecideWorkspaceAttachment(ctx, api.chatDaemon.ForkWorkspaceReuse(chat), chat.ID, req.ToolCallID, req.Approve)
	switch {
	case errors.Is(err, chattool.ErrWorkspaceAttachmentNotPending):
		httpapi.Write(ctx, rw, http.StatusConflict, codersdk.Response{
			Message: "This attachment request was already answered or was replaced.",
		})
		return
	case err != nil:
		writeForkWorkspaceReuseError(rw, err)
		return
	}
	if decision.Chat != nil {
		api.chatDaemon.ForkPublishChatUpdated(*decision.Chat)
	}
	if decision.Changed {
		// The answer reaches the chat as a message that names the
		// request, so the chat cannot take it for words the user typed.
		_, err := api.sendChatMessage(ctx, apiKey.UserID, chat, codersdk.CreateChatMessageRequest{
			Content: []codersdk.ChatInputPart{{
				Type: codersdk.ChatInputPartTypeText,
				Text: chattool.WorkspaceAttachmentOutcome(decision.Request),
			}},
			BusyBehavior: codersdk.ChatBusyBehaviorQueue,
		})
		if err != nil {
			writeChatError(ctx, rw, err)
			return
		}
	}
	httpapi.Write(ctx, rw, http.StatusOK, forkWorkspaceAttachmentResponse(decision.Request))
}

func forkWorkspaceAttachmentResponse(row forkdb.ChatWorkspaceAttachmentRequest) codersdk.ForkChatWorkspaceAttachmentRequest {
	out := codersdk.ForkChatWorkspaceAttachmentRequest{
		ToolCallID:             row.ToolCallID,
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
