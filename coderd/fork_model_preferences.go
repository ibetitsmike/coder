package coderd

// This file is fork code: it serves the model preferences of the
// fork-model-preferences experiment. registerForkChatRoutes mounts these
// handlers. A preference changes only what the model picker shows, so nothing
// here reads or changes model routing, defaults, overrides or access.

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/codersdk"
)

// @Summary Get the caller's model preferences in an organization
// @ID get-the-callers-model-preferences-in-an-organization
// @Description Returns the models that the caller marked as favorite or
// @Description hidden in the organization. Models the caller can no longer
// @Description read are left out. Preferences change only what the model
// @Description picker shows. Requires the fork-model-preferences experiment.
// @Security CoderSessionToken
// @Produce json
// @Tags Chats
// @Param organization path string true "Organization name or ID"
// @Success 200 {array} codersdk.ChatModelPreference
// @Router /api/v2/chats/fork/organizations/{organization}/model-preferences [get]
// @x-apidocgen {"skip": true}
func (api *API) forkChatModelPreferences(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := httpmw.APIKey(r).UserID
	if !api.Authorize(r, policy.ActionReadPersonal, rbac.ResourceUserObject(userID)) {
		httpapi.Forbidden(rw)
		return
	}
	readable, ok := api.forkReadableChatModelIDs(rw, r)
	if !ok {
		return
	}
	prefs, err := api.readForkChatModelPreferences(ctx, userID, httpmw.OrganizationParam(r).ID, readable)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, prefs)
}

// @Summary Set the caller's preference for a model
// @ID set-the-callers-preference-for-a-model
// @Description Marks a model as favorite or hidden for the caller, or clears
// @Description the mark with default, and returns all of the caller's
// @Description preferences in the organization. A model the caller cannot
// @Description read returns 404. Requires the fork-model-preferences
// @Description experiment.
// @Security CoderSessionToken
// @Accept json
// @Produce json
// @Tags Chats
// @Param organization path string true "Organization name or ID"
// @Param model path string true "Model ID" format(uuid)
// @Param request body codersdk.UpdateChatModelPreferenceRequest true "Request body"
// @Success 200 {array} codersdk.ChatModelPreference
// @Router /api/v2/chats/fork/organizations/{organization}/model-preferences/{model} [put]
// @x-apidocgen {"skip": true}
func (api *API) putForkChatModelPreference(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	modelID, ok := httpmw.ParseUUIDParam(rw, r, "model")
	if !ok {
		return
	}
	var req codersdk.UpdateChatModelPreferenceRequest
	if !httpapi.Read(ctx, rw, r, &req) {
		return
	}
	switch req.Preference {
	case codersdk.ChatModelPreferenceDefault, codersdk.ChatModelPreferenceFavorite, codersdk.ChatModelPreferenceHidden:
	default:
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message: "Invalid model preference.",
			Detail:  fmt.Sprintf("preference %q must be default, favorite or hidden.", req.Preference),
		})
		return
	}
	readable, ok := api.forkReadableChatModelIDs(rw, r)
	if !ok {
		return
	}
	// A model the caller cannot use in this organization, including one
	// that was deleted, revoked or belongs to another organization, is not
	// found, so the response never tells it apart from a missing one.
	if _, ok := readable[modelID]; !ok {
		httpapi.ResourceNotFound(rw)
		return
	}

	userID := httpmw.APIKey(r).UserID
	// The response lists the preferences, so a caller that may change them
	// but not read them is refused before anything is written.
	userObject := rbac.ResourceUserObject(userID)
	if !api.Authorize(r, policy.ActionUpdatePersonal, userObject) || !api.Authorize(r, policy.ActionReadPersonal, userObject) {
		httpapi.Forbidden(rw)
		return
	}
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	organizationID := httpmw.OrganizationParam(r).ID
	if req.Preference == codersdk.ChatModelPreferenceDefault {
		err = fdb.DeleteChatUserModelPreference(ctx, forkdb.DeleteChatUserModelPreferenceParams{
			OrganizationID: organizationID,
			UserID:         userID,
			ModelConfigID:  modelID,
		})
	} else {
		_, err = fdb.UpsertChatUserModelPreference(ctx, forkdb.UpsertChatUserModelPreferenceParams{
			OrganizationID: organizationID,
			UserID:         userID,
			ModelConfigID:  modelID,
			Preference:     string(req.Preference),
			UpdatedAt:      dbtime.Now(),
		})
	}
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	prefs, err := api.readForkChatModelPreferences(ctx, userID, organizationID, readable)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, prefs)
}

// forkReadableChatModelIDs returns the models of the organization that the
// caller can read, with the same checks as the model catalog. It writes the
// response and returns false when the caller may not list models there.
func (api *API) forkReadableChatModelIDs(rw http.ResponseWriter, r *http.Request) (map[uuid.UUID]struct{}, bool) {
	if !chatModelConfigReadScope(httpmw.APIKey(r).Scopes) {
		httpapi.Forbidden(rw)
		return nil, false
	}
	configs, visible, err := api.readableChatModelsInOrganization(r.Context(), r, httpmw.OrganizationParam(r))
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return nil, false
	}
	if !visible {
		httpapi.ResourceNotFound(rw)
		return nil, false
	}
	ids := make(map[uuid.UUID]struct{}, len(configs))
	for _, config := range configs {
		ids[config.ID] = struct{}{}
	}
	return ids, true
}

// readForkChatModelPreferences reads the preferences of userID in an
// organization as the actor in ctx, so dbauthz enforces that the actor may
// read them. It drops the preferences of models outside readable, so a model
// that was deleted or revoked disappears from the list and comes back with
// its preference if access returns. The result is never nil, so a response
// never writes null.
func (api *API) readForkChatModelPreferences(ctx context.Context, userID, organizationID uuid.UUID, readable map[uuid.UUID]struct{}) ([]codersdk.ChatModelPreference, error) {
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		return nil, err
	}
	rows, err := fdb.GetChatUserModelPreferences(ctx, forkdb.GetChatUserModelPreferencesParams{
		UserID:         userID,
		OrganizationID: organizationID,
	})
	if err != nil {
		return nil, err
	}
	prefs := make([]codersdk.ChatModelPreference, 0, len(rows))
	for _, row := range rows {
		if _, ok := readable[row.ModelConfigID]; !ok {
			continue
		}
		prefs = append(prefs, codersdk.ChatModelPreference{
			ModelID:    row.ModelConfigID,
			Preference: codersdk.ChatModelPreferenceValue(row.Preference),
		})
	}
	return prefs, nil
}
