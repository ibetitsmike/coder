package coderd

// This file is fork code: it serves the workspace reuse confirmation policy
// of the fork-workspace-reuse experiment.

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

// @Summary Get organization workspace reuse policy
// @Description Returns whether the organization requires confirmation before a chat attaches an existing workspace. Any organization member can read it. Experimental: requires the fork-workspace-reuse experiment.
// @ID get-organization-workspace-reuse-policy
// @Security CoderSessionToken
// @Tags Chats
// @Produce json
// @Param organization path string true "Organization ID" format(uuid)
// @Success 200 {object} codersdk.ForkOrganizationWorkspaceReusePolicy
// @Router /api/v2/chats/fork/organizations/{organization}/workspace-reuse-policy [get]
func (api *API) forkOrganizationWorkspaceReusePolicy(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	organization := httpmw.OrganizationParam(r)
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	row, err := fdb.GetChatOrganizationWorkspaceReusePolicy(ctx, organization.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeForkWorkspaceReuseError(rw, err)
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, codersdk.ForkOrganizationWorkspaceReusePolicy{
		RequireConfirmation: row.RequireConfirmation,
	})
}

// @Summary Update organization workspace reuse policy
// @Description Sets whether the organization requires confirmation before a chat attaches an existing workspace. Only users who can update chat model configs in the organization can change it. Experimental: requires the fork-workspace-reuse experiment.
// @ID update-organization-workspace-reuse-policy
// @Security CoderSessionToken
// @Tags Chats
// @Accept json
// @Produce json
// @Param organization path string true "Organization ID" format(uuid)
// @Param request body codersdk.ForkOrganizationWorkspaceReusePolicy true "Request body"
// @Success 200 {object} codersdk.ForkOrganizationWorkspaceReusePolicy
// @Router /api/v2/chats/fork/organizations/{organization}/workspace-reuse-policy [put]
func (api *API) updateForkOrganizationWorkspaceReusePolicy(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	organization := httpmw.OrganizationParam(r)
	if !api.Authorize(r, policy.ActionUpdate, rbac.ResourceChatModelConfig.InOrg(organization.ID)) {
		// Members can read the policy, so a refused update is a 403.
		httpapi.Forbidden(rw)
		return
	}
	var req codersdk.ForkOrganizationWorkspaceReusePolicy
	if !httpapi.Read(ctx, rw, r, &req) {
		return
	}
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	row, err := fdb.UpsertChatOrganizationWorkspaceReusePolicy(ctx, forkdb.UpsertChatOrganizationWorkspaceReusePolicyParams{
		OrganizationID:      organization.ID,
		RequireConfirmation: req.RequireConfirmation,
	})
	if err != nil {
		writeForkWorkspaceReuseError(rw, err)
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, codersdk.ForkOrganizationWorkspaceReusePolicy{
		RequireConfirmation: row.RequireConfirmation,
	})
}

// @Summary Get member workspace reuse confirmation
// @Description Returns the member's workspace reuse preference and whether confirmation is required for them, given the organization policy. Experimental: requires the fork-workspace-reuse experiment.
// @ID get-member-workspace-reuse-confirmation
// @Security CoderSessionToken
// @Tags Chats
// @Produce json
// @Param organization path string true "Organization ID" format(uuid)
// @Param user path string true "User ID, username, or me"
// @Success 200 {object} codersdk.ForkMemberWorkspaceReuseConfirmation
// @Router /api/v2/chats/fork/organizations/{organization}/members/{user}/workspace-reuse [get]
func (api *API) forkMemberWorkspaceReuse(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	member := httpmw.OrganizationMemberParam(r)
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	confirmation, err := chattool.LoadWorkspaceReuseConfirmation(ctx, fdb, member.OrganizationID, member.UserID)
	if err != nil {
		writeForkWorkspaceReuseError(rw, err)
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, forkMemberWorkspaceReuseResponse(confirmation))
}

// @Summary Update member workspace reuse preference
// @Description Sets whether the member skips confirmation before a chat attaches an existing workspace. Only the member can set their own preference. When the organization requires confirmation, the opt-out has no effect. Experimental: requires the fork-workspace-reuse experiment.
// @ID update-member-workspace-reuse-preference
// @Security CoderSessionToken
// @Tags Chats
// @Accept json
// @Produce json
// @Param organization path string true "Organization ID" format(uuid)
// @Param user path string true "User ID, username, or me"
// @Param request body codersdk.ForkMemberWorkspaceReusePreference true "Request body"
// @Success 200 {object} codersdk.ForkMemberWorkspaceReuseConfirmation
// @Router /api/v2/chats/fork/organizations/{organization}/members/{user}/workspace-reuse [put]
func (api *API) updateForkMemberWorkspaceReuse(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	member := httpmw.OrganizationMemberParam(r)
	// The opt-out is the member's own consent, so nobody else may set it.
	if member.UserID != httpmw.APIKey(r).UserID {
		httpapi.Write(ctx, rw, http.StatusForbidden, codersdk.Response{
			Message: "Only the member can change their workspace reuse preference.",
		})
		return
	}
	var req codersdk.ForkMemberWorkspaceReusePreference
	if !httpapi.Read(ctx, rw, r, &req) {
		return
	}
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	// An opt-out is stored under a mandate too. It stays without effect
	// until the organization drops the mandate.
	_, err = fdb.UpsertChatMemberWorkspaceReusePreference(ctx, forkdb.UpsertChatMemberWorkspaceReusePreferenceParams{
		OrganizationID:   member.OrganizationID,
		UserID:           member.UserID,
		SkipConfirmation: req.SkipConfirmation,
	})
	if err != nil {
		writeForkWorkspaceReuseError(rw, err)
		return
	}
	confirmation, err := chattool.LoadWorkspaceReuseConfirmation(ctx, fdb, member.OrganizationID, member.UserID)
	if err != nil {
		writeForkWorkspaceReuseError(rw, err)
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, forkMemberWorkspaceReuseResponse(confirmation))
}

func forkMemberWorkspaceReuseResponse(c chattool.WorkspaceReuseConfirmation) codersdk.ForkMemberWorkspaceReuseConfirmation {
	return codersdk.ForkMemberWorkspaceReuseConfirmation{
		SkipRequested:       c.SkipRequested,
		Mandated:            c.Mandated,
		RequireConfirmation: c.Required(),
	}
}

func writeForkWorkspaceReuseError(rw http.ResponseWriter, err error) {
	if httpapi.Is404Error(err) {
		httpapi.ResourceNotFound(rw)
		return
	}
	httpapi.InternalServerError(rw, err)
}
