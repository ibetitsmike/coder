package coderd

// This file is fork code: it answers the request_workspace call of a chat
// (fork-workspace-reuse). registerForkChatRoutes mounts the handler.

import (
	"errors"
	"net/http"

	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
)

// @Summary Answer chat workspace request
// @ID answer-chat-workspace-request
// @Security CoderSessionToken
// @Accept json
// @Tags Chats
// @Param chat path string true "Chat ID" format(uuid)
// @Param request body codersdk.ChatWorkspaceRequestAnswer true "Answer"
// @Success 204
// @Router /api/v2/chats/fork/{chat}/workspace-request/answer [post]
// @x-apidocgen {"skip": true}
// @Description Approves or declines the pending request of the chat to use
// @Description an existing workspace. Only the chat owner can answer. An
// @Description approval checks the workspace again and makes it the workspace
// @Description of the chat. When a check fails, nothing changes.
func (api *API) postChatWorkspaceRequestAnswer(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat := httpmw.ChatParam(r)
	if maybeWriteChatError(ctx, rw, api.checkSendChatMessage(ctx, httpmw.APIKey(r).UserID, chat)) {
		return
	}
	var req codersdk.ChatWorkspaceRequestAnswer
	if !httpapi.Read(ctx, rw, r, &req) {
		return
	}
	err := api.chatDaemon.AnswerWorkspaceRequest(ctx, chat, req.ToolCallID, req.Approve)
	switch {
	case errors.Is(err, chatd.ErrWorkspaceRequestNotPending):
		httpapi.Write(ctx, rw, http.StatusConflict, codersdk.Response{Message: "The chat does not wait for an answer to this request."})
	case errors.Is(err, chatd.ErrWorkspaceRequestRefused):
		httpapi.Write(ctx, rw, http.StatusConflict, codersdk.Response{Message: "This chat cannot use the workspace any more. Nothing was changed."})
	case err != nil:
		writeChatError(ctx, rw, api.sendChatMessageError(err))
	default:
		rw.WriteHeader(http.StatusNoContent)
	}
}
