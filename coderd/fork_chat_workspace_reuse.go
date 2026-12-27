package coderd

// This file is fork code: it serves the settings of the fork-workspace-reuse
// experiment. registerForkChatRoutes mounts the handlers.

import (
	"context"
	"net/http"
	"strconv"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
)

const forkChatOperationalSettingWorkspaceReuseRequireConfirmation chatOperationalSetting = chatd.WorkspaceReuseRequireConfirmationKey

// @Summary Get chat workspace reuse policy
// @Description Returns whether every chat has to ask before it uses an existing workspace. Any authenticated user can read this setting.
// @ID get-chat-workspace-reuse-policy
// @Security CoderSessionToken
// @Tags Chats
// @Produce json
// @Success 200 {object} codersdk.ChatWorkspaceReusePolicy
// @Router /api/v2/chats/fork/config/workspace-reuse [get]
func (api *API) chatWorkspaceReusePolicy(rw http.ResponseWriter, r *http.Request) {
	required, err := chatd.WorkspaceReuseConfirmationRequired(r.Context(), api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	httpapi.Write(r.Context(), rw, http.StatusOK, codersdk.ChatWorkspaceReusePolicy{RequireConfirmation: required})
}

// @Summary Update chat workspace reuse policy
// @Description Sets whether every chat has to ask before it uses an existing workspace. Requires permission to update deployment configuration.
// @ID update-chat-workspace-reuse-policy
// @Security CoderSessionToken
// @Tags Chats
// @Accept json
// @Param request body codersdk.ChatWorkspaceReusePolicy true "Workspace reuse policy"
// @Success 204
// @Router /api/v2/chats/fork/config/workspace-reuse [put]
func (api *API) putChatWorkspaceReusePolicy(rw http.ResponseWriter, r *http.Request) {
	putChatOperationalSetting(api, rw, r, forkChatOperationalSettingWorkspaceReuseRequireConfirmation, "Failed to update the workspace reuse policy.",
		func(ctx context.Context, req codersdk.ChatWorkspaceReusePolicy) (string, func(database.Store) error, *codersdk.Response) {
			value := strconv.FormatBool(req.RequireConfirmation)
			return value, func(tx database.Store) error {
				//nolint:gocritic // The caller may update the deployment config, and only the system writes runtime config.
				return tx.UpsertRuntimeConfig(dbauthz.AsSystemRestricted(ctx), database.UpsertRuntimeConfigParams{Key: chatd.WorkspaceReuseRequireConfirmationKey, Value: value})
			}, nil
		})
}

// @Summary Get user chat workspace reuse setting
// @Description Returns whether your chats can use a workspace of yours without a question.
// @ID get-user-chat-workspace-reuse-setting
// @Security CoderSessionToken
// @Tags Chats
// @Produce json
// @Success 200 {object} codersdk.ChatWorkspaceReuseSettings
// @Router /api/v2/chats/fork/config/user-workspace-reuse [get]
func (api *API) chatWorkspaceReuseSettings(rw http.ResponseWriter, r *http.Request) {
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	skip, err := fdb.GetUserChatWorkspaceReuseSkipConfirmation(r.Context(), httpmw.APIKey(r).UserID)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	httpapi.Write(r.Context(), rw, http.StatusOK, codersdk.ChatWorkspaceReuseSettings{SkipConfirmation: skip})
}

// @Summary Update user chat workspace reuse setting
// @Description Sets whether your chats can use a workspace of yours without a question. It has no effect while the deployment requires a confirmation.
// @ID update-user-chat-workspace-reuse-setting
// @Security CoderSessionToken
// @Tags Chats
// @Accept json
// @Param request body codersdk.ChatWorkspaceReuseSettings true "Workspace reuse setting"
// @Success 204
// @Router /api/v2/chats/fork/config/user-workspace-reuse [put]
func (api *API) putChatWorkspaceReuseSettings(rw http.ResponseWriter, r *http.Request) {
	var req codersdk.ChatWorkspaceReuseSettings
	if !httpapi.Read(r.Context(), rw, r, &req) {
		return
	}
	fdb, err := forkdb.From(api.Database)
	if err == nil {
		err = fdb.UpsertUserChatWorkspaceReuseSkipConfirmation(r.Context(), forkdb.UpsertUserChatWorkspaceReuseSkipConfirmationParams{
			UserID: httpmw.APIKey(r).UserID, SkipConfirmation: req.SkipConfirmation,
		})
	}
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}
