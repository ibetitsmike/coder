package coderd

// This file is fork code: it reads and answers the request_workspace call of a
// chat (fork-workspace-reuse). registerForkChatRoutes mounts the handlers.

import (
	"errors"
	"net/http"

	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
)

// @Summary Get chat workspace request
// @ID get-chat-workspace-request
// @Security CoderSessionToken
// @Produce json
// @Tags Chats
// @Param chat path string true "Chat ID" format(uuid)
// @Success 200 {object} codersdk.ChatWorkspaceRequest
// @Success 204
// @Router /api/v2/chats/fork/{chat}/workspace-request [get]
// @x-apidocgen {"skip": true}
// @Description Returns the request of the chat to use an existing workspace
// @Description while it waits for an answer, or 204. Only the chat owner can
// @Description read it.
func (api *API) getChatWorkspaceRequest(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat := httpmw.ChatParam(r)
	if maybeWriteChatError(ctx, rw, api.checkSendChatMessage(ctx, httpmw.APIKey(r).UserID, chat)) {
		return
	}
	request, err := api.chatDaemon.PendingWorkspaceRequest(ctx, chat)
	switch {
	case errors.Is(err, chatd.ErrWorkspaceRequestNotPending):
		rw.WriteHeader(http.StatusNoContent)
	case err != nil:
		httpapi.InternalServerError(rw, err)
	default:
		httpapi.Write(ctx, rw, http.StatusOK, request)
	}
}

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
	err := api.chatDaemon.AnswerWorkspaceRequest(ctx, chat, req)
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
