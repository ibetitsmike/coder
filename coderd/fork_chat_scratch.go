package coderd

// This file is fork code: it serves the shared-workspace check of the
// fork-chat-scratch experiment. registerForkChatRoutes mounts the handler.

import (
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/codersdk"
)

// forkActiveChatStatuses are the statuses of a chat that has not finished.
var forkActiveChatStatuses = []database.ChatStatus{
	database.ChatStatusRunning,
	database.ChatStatusInterrupting,
	database.ChatStatusRequiresAction,
	database.ChatStatusPaused,
}

// @Summary Check for other active chats on a workspace
// @ID check-for-other-active-chats-on-a-workspace
// @Security CoderSessionToken
// @Produce json
// @Tags Chats
// @Param workspace path string true "Workspace ID" format(uuid)
// @Param exclude_chat query string false "Chat ID to leave out" format(uuid)
// @Success 200 {object} codersdk.ForkWorkspaceActiveChats
// @Router /api/v2/chats/fork/workspaces/{workspace}/active-chats [get]
// @x-apidocgen {"skip": true}
// @Description Tells a user who could attach the workspace to a chat whether
// @Description another chat is active on it. It counts the chats of every
// @Description user but returns only a boolean.
func (api *API) forkWorkspaceActiveChats(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	workspace := httpmw.WorkspaceParam(r)
	// Attaching a workspace to a chat needs SSH access to it, as in
	// validateChatWorkspaceSelection, so only such a user learns the answer.
	if !api.Authorize(r, policy.ActionSSH, workspace) {
		httpapi.ResourceNotFound(rw)
		return
	}

	parser := httpapi.NewQueryParamParser()
	excludeChatID := parser.UUID(r.URL.Query(), uuid.Nil, "exclude_chat")
	parser.ErrorExcessParams(r.URL.Query())
	if len(parser.Errors) > 0 {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message:     "Invalid query parameters.",
			Validations: parser.Errors,
		})
		return
	}

	// The caller may not read the other chats, so read them as the system
	// and return only whether one is active.
	//nolint:gocritic // The response holds no detail of the chats read.
	chats, err := api.Database.GetChatsByWorkspaceIDs(dbauthz.AsSystemRestricted(ctx), []uuid.UUID{workspace.ID})
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Failed to get the chats of the workspace.",
			Detail:  err.Error(),
		})
		return
	}
	active := slices.ContainsFunc(chats, func(chat database.Chat) bool {
		return chat.ID != excludeChatID && slices.Contains(forkActiveChatStatuses, chat.Status)
	})
	httpapi.Write(ctx, rw, http.StatusOK, codersdk.ForkWorkspaceActiveChats{OtherActiveChats: active})
}
