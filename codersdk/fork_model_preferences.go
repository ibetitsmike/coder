package codersdk

// This file is fork code: it holds the model preference types and client
// methods of the fork-model-preferences experiment.

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/uuid"
)

// ChatModelPreferenceValue is how the model picker shows one model to its
// user. It never changes which models the user may use or which model a chat
// runs on.
type ChatModelPreferenceValue string

const (
	// ChatModelPreferenceDefault shows the model as usual. Setting it
	// restores a favorite or hidden model.
	ChatModelPreferenceDefault ChatModelPreferenceValue = "default"
	// ChatModelPreferenceFavorite lists the model first.
	ChatModelPreferenceFavorite ChatModelPreferenceValue = "favorite"
	// ChatModelPreferenceHidden leaves the model out of the picker unless
	// the user shows all models.
	ChatModelPreferenceHidden ChatModelPreferenceValue = "hidden"
)

// ChatModelPreference is the stored preference of the caller for one model.
type ChatModelPreference struct {
	ModelID uuid.UUID `json:"model_id" format:"uuid"`
	// Preference is favorite or hidden. The API never returns default,
	// because a model without a preference has no entry.
	Preference ChatModelPreferenceValue `json:"preference" example:"favorite"`
}

// UpdateChatModelPreferenceRequest sets the caller's preference for one
// model.
type UpdateChatModelPreferenceRequest struct {
	Preference ChatModelPreferenceValue `json:"preference"`
}

func forkChatModelPreferencesPath(organizationID uuid.UUID) string {
	return fmt.Sprintf("/api/v2/chats/fork/organizations/%s/model-preferences", organizationID)
}

// ChatModelPreferences returns the caller's model preferences in an
// organization. It lists only models that the caller can still use there.
func (c *Client) ChatModelPreferences(ctx context.Context, organizationID uuid.UUID) ([]ChatModelPreference, error) {
	return requestJSON[[]ChatModelPreference](ctx, c, http.MethodGet, forkChatModelPreferencesPath(organizationID), http.StatusOK, nil)
}

// UpdateChatModelPreference sets the caller's preference for one model of an
// organization and returns the caller's preferences there.
func (c *Client) UpdateChatModelPreference(ctx context.Context, organizationID, modelID uuid.UUID, req UpdateChatModelPreferenceRequest) ([]ChatModelPreference, error) {
	return requestJSON[[]ChatModelPreference](ctx, c, http.MethodPut, fmt.Sprintf("%s/%s", forkChatModelPreferencesPath(organizationID), modelID), http.StatusOK, req)
}
