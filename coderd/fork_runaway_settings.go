package coderd

// This file is fork code: it serves the organization settings of the
// fork-runaway-guard experiment.

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
)

// @Summary Get organization runaway settings
// @Description Returns the settings that detect repeated tool calls and limit how many chats and workspaces agents create.
// @ID get-organization-runaway-settings
// @Security CoderSessionToken
// @Tags Chats
// @Produce json
// @Param organization path string true "Organization ID" format(uuid)
// @Success 200 {object} codersdk.ForkOrganizationRunawaySettingsResponse
// @Router /api/v2/chats/fork/organizations/{organization}/runaway-guard [get]
func (api *API) forkOrganizationRunawaySettings(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	organization := httpmw.OrganizationParam(r)
	if !api.Authorize(r, policy.ActionRead, rbac.ResourceChatModelConfig.InOrg(organization.ID)) {
		httpapi.ResourceNotFound(rw)
		return
	}
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	row, err := fdb.GetChatOrganizationRunawaySettings(ctx, organization.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		httpapi.InternalServerError(rw, err)
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, forkOrganizationRunawaySettingsResponse(row))
}

// @Summary Update organization runaway settings
// @Description Replaces the settings. A field that the request leaves out uses the default. A hint must be below the pause of its rule. When only one of them is set, it wins, and the default of the other one moves next to it.
// @ID update-organization-runaway-settings
// @Security CoderSessionToken
// @Tags Chats
// @Accept json
// @Produce json
// @Param organization path string true "Organization ID" format(uuid)
// @Param request body codersdk.ForkOrganizationRunawaySettings true "Request body"
// @Success 200 {object} codersdk.ForkOrganizationRunawaySettingsResponse
// @Router /api/v2/chats/fork/organizations/{organization}/runaway-guard [put]
func (api *API) updateForkOrganizationRunawaySettings(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	organization := httpmw.OrganizationParam(r)
	fa, commitAudit := api.initForkAudit(rw, r, "runaway_settings", forkAuditUpdate)
	defer commitAudit()
	object := rbac.ResourceChatModelConfig.InOrg(organization.ID)
	if !api.Authorize(r, policy.ActionUpdate, object) {
		if api.Authorize(r, policy.ActionRead, object) {
			httpapi.Forbidden(rw)
		} else {
			httpapi.ResourceNotFound(rw)
		}
		return
	}
	fa.target(organization, uuid.Nil, "")

	var req codersdk.ForkOrganizationRunawaySettings
	if !httpapi.Read(ctx, rw, r, &req) {
		return
	}
	if validations := validateForkOrganizationRunawaySettings(req); len(validations) > 0 {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message:     "Invalid runaway settings.",
			Validations: validations,
		})
		return
	}
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	// The caller may hold update without read, so the audit-only read runs as
	// the system.
	//nolint:gocritic // Authorized by the update check above.
	old, err := fdb.GetChatOrganizationRunawaySettings(dbauthz.AsSystemRestricted(ctx), organization.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		httpapi.InternalServerError(rw, err)
		return
	}
	params := forkdb.UpsertChatOrganizationRunawaySettingsParams{
		OrganizationID:           organization.ID,
		SameResultHint:           forkNullInt32(req.SameResultHint),
		SameResultPause:          forkNullInt32(req.SameResultPause),
		SameFailureHint:          forkNullInt32(req.SameFailureHint),
		SameFailurePause:         forkNullInt32(req.SameFailurePause),
		SameFailureSlowHint:      forkNullInt32(req.SameFailureSlowHint),
		SameFailureSlowPause:     forkNullInt32(req.SameFailureSlowPause),
		NoNewCommandHint:         forkNullInt32(req.NoNewCommandHint),
		NoNewCommandPause:        forkNullInt32(req.NoNewCommandPause),
		MaxChatsPerRootChat:      forkNullInt32(req.MaxChatsPerRootChat),
		MaxChatsPerUser:          forkNullInt32(req.MaxChatsPerUser),
		MaxWorkspacesPerRootChat: forkNullInt32(req.MaxWorkspacesPerRootChat),
		MaxWorkspacesPerUser:     forkNullInt32(req.MaxWorkspacesPerUser),
	}
	if req.Mode != nil {
		params.Mode = sql.NullString{String: string(*req.Mode), Valid: true}
	}
	row, err := fdb.UpsertChatOrganizationRunawaySettings(ctx, params)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	fa.diff(convertForkOrganizationRunawaySettings(old), convertForkOrganizationRunawaySettings(row))
	httpapi.Write(ctx, rw, http.StatusOK, forkOrganizationRunawaySettingsResponse(row))
}

func validateForkOrganizationRunawaySettings(req codersdk.ForkOrganizationRunawaySettings) []codersdk.ValidationError {
	var validations []codersdk.ValidationError
	inRange := func(field string, value *int32, lowest, highest int32) {
		if value != nil && (*value < lowest || *value > highest) {
			validations = append(validations, codersdk.ValidationError{Field: field, Detail: fmt.Sprintf("Must be between %d and %d.", lowest, highest)})
		}
	}
	if req.Mode != nil && !slices.Contains([]codersdk.ForkRunawayMode{codersdk.ForkRunawayModeOff, codersdk.ForkRunawayModeObserve, codersdk.ForkRunawayModePause}, *req.Mode) {
		validations = append(validations, codersdk.ValidationError{Field: "mode", Detail: "Must be off, observe or pause."})
	}
	for _, rule := range []struct {
		name        string
		hint, pause *int32
	}{
		{"same_result", req.SameResultHint, req.SameResultPause},
		{"same_failure", req.SameFailureHint, req.SameFailurePause},
		{"same_failure_slow", req.SameFailureSlowHint, req.SameFailureSlowPause},
		{"no_new_command", req.NoNewCommandHint, req.NoNewCommandPause},
	} {
		inRange(rule.name+"_hint", rule.hint, codersdk.MinForkRunawayThreshold, codersdk.MaxForkRunawayThreshold-1)
		inRange(rule.name+"_pause", rule.pause, codersdk.MinForkRunawayThreshold+1, codersdk.MaxForkRunawayThreshold)
		if rule.hint != nil && rule.pause != nil && *rule.hint >= *rule.pause {
			validations = append(validations, codersdk.ValidationError{Field: rule.name + "_hint", Detail: "Must be below the pause."})
		}
	}
	inRange("max_chats_per_root_chat", req.MaxChatsPerRootChat, 1, codersdk.MaxForkRunawayCreationLimit)
	inRange("max_chats_per_user", req.MaxChatsPerUser, 1, codersdk.MaxForkRunawayCreationLimit)
	inRange("max_workspaces_per_root_chat", req.MaxWorkspacesPerRootChat, 1, codersdk.MaxForkRunawayCreationLimit)
	inRange("max_workspaces_per_user", req.MaxWorkspacesPerUser, 1, codersdk.MaxForkRunawayCreationLimit)
	return validations
}

func forkOrganizationRunawaySettingsResponse(row forkdb.ChatOrganizationRunawaySetting) codersdk.ForkOrganizationRunawaySettingsResponse {
	return codersdk.ForkOrganizationRunawaySettingsResponse{
		Organization: convertForkOrganizationRunawaySettings(row),
		Default:      chatd.EffectiveRunawaySettings(forkdb.ChatOrganizationRunawaySetting{}),
		Effective:    chatd.EffectiveRunawaySettings(row),
	}
}

func convertForkOrganizationRunawaySettings(row forkdb.ChatOrganizationRunawaySetting) codersdk.ForkOrganizationRunawaySettings {
	settings := codersdk.ForkOrganizationRunawaySettings{
		SameResultHint:           forkInt32Ptr(row.SameResultHint),
		SameResultPause:          forkInt32Ptr(row.SameResultPause),
		SameFailureHint:          forkInt32Ptr(row.SameFailureHint),
		SameFailurePause:         forkInt32Ptr(row.SameFailurePause),
		SameFailureSlowHint:      forkInt32Ptr(row.SameFailureSlowHint),
		SameFailureSlowPause:     forkInt32Ptr(row.SameFailureSlowPause),
		NoNewCommandHint:         forkInt32Ptr(row.NoNewCommandHint),
		NoNewCommandPause:        forkInt32Ptr(row.NoNewCommandPause),
		MaxChatsPerRootChat:      forkInt32Ptr(row.MaxChatsPerRootChat),
		MaxChatsPerUser:          forkInt32Ptr(row.MaxChatsPerUser),
		MaxWorkspacesPerRootChat: forkInt32Ptr(row.MaxWorkspacesPerRootChat),
		MaxWorkspacesPerUser:     forkInt32Ptr(row.MaxWorkspacesPerUser),
	}
	if row.Mode.Valid {
		mode := codersdk.ForkRunawayMode(row.Mode.String)
		settings.Mode = &mode
	}
	return settings
}
