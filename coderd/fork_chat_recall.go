package coderd

// This file is fork code: it serves the organization setting of the
// fork-chat-recall experiment.

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
)

// maxForkRecallModelRunes matches the check on
// chat_recall_settings.embedding_model.
const maxForkRecallModelRunes = 200

// @Summary Get organization chat recall setting
// @ID get-organization-chat-recall-setting
// @Security CoderSessionToken
// @Tags Chats
// @Produce json
// @Param organization path string true "Organization ID" format(uuid)
// @Success 200 {object} codersdk.ForkChatRecall
// @Router /api/v2/chats/fork/organizations/{organization}/recall [get]
func (api *API) forkChatRecall(rw http.ResponseWriter, r *http.Request) {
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
	row, err := fdb.GetChatRecallSettings(ctx, organization.ID)
	if errors.Is(err, sql.ErrNoRows) {
		httpapi.Write(ctx, rw, http.StatusOK, codersdk.ForkChatRecall{})
		return
	}
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error fetching organization chat recall setting.",
			Detail:  err.Error(),
		})
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, convertForkChatRecall(row))
}

// @Summary Update organization chat recall setting
// @ID update-organization-chat-recall-setting
// @Security CoderSessionToken
// @Tags Chats
// @Accept json
// @Produce json
// @Param organization path string true "Organization ID" format(uuid)
// @Param request body codersdk.ForkChatRecallSettings true "Request body"
// @Success 200 {object} codersdk.ForkChatRecall
// @Router /api/v2/chats/fork/organizations/{organization}/recall [put]
func (api *API) putForkChatRecall(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	organization := httpmw.OrganizationParam(r)
	if !api.authorizeForkChatRecallUpdate(rw, r, organization) {
		return
	}
	var req codersdk.ForkChatRecallSettings
	if !httpapi.Read(ctx, rw, r, &req) {
		return
	}
	req.EmbeddingModel = strings.TrimSpace(req.EmbeddingModel)

	var validations []codersdk.ValidationError
	if n := utf8.RuneCountInString(req.EmbeddingModel); n == 0 || n > maxForkRecallModelRunes {
		validations = append(validations, codersdk.ValidationError{Field: "embedding_model", Detail: "Must have 1 to 200 characters."})
	}
	//nolint:gocritic // Provider summaries hold no secret, and organization
	// admins choose among the providers for chat models too.
	provider, err := api.Database.GetAIProviderSummaryByID(dbauthz.AsAIProviderMetadataReader(ctx), req.AIProviderID)
	switch {
	case errors.Is(err, sql.ErrNoRows) || (err == nil && !provider.Enabled):
		validations = append(validations, codersdk.ValidationError{Field: "ai_provider_id", Detail: "Must be an enabled AI provider."})
	case err != nil:
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error fetching the AI provider.",
			Detail:  err.Error(),
		})
		return
	case !chatd.ForkRecallProviderSupported(provider.Type):
		validations = append(validations, codersdk.ValidationError{Field: "ai_provider_id", Detail: "Must be an OpenAI or OpenAI-compatible provider."})
	}
	if len(validations) > 0 {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message:     "Invalid chat recall setting.",
			Validations: validations,
		})
		return
	}

	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	row, err := fdb.UpsertChatRecallSettings(ctx, forkdb.UpsertChatRecallSettingsParams{
		OrganizationID: organization.ID,
		AIProviderID:   req.AIProviderID,
		EmbeddingModel: req.EmbeddingModel,
	})
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error updating organization chat recall setting.",
			Detail:  err.Error(),
		})
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, convertForkChatRecall(row))
}

// @Summary Turn off organization chat recall
// @ID turn-off-organization-chat-recall
// @Description Deletes the recall index of the organization. The chats stay.
// @Security CoderSessionToken
// @Tags Chats
// @Param organization path string true "Organization ID" format(uuid)
// @Success 204
// @Router /api/v2/chats/fork/organizations/{organization}/recall [delete]
func (api *API) deleteForkChatRecall(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	organization := httpmw.OrganizationParam(r)
	if !api.authorizeForkChatRecallUpdate(rw, r, organization) {
		return
	}
	err := forkdb.InTx(api.Database, func(_ database.Store, ftx forkdb.Store) error {
		if err := ftx.DeleteChatRecallSettings(ctx, organization.ID); err != nil {
			return xerrors.Errorf("delete settings: %w", err)
		}
		if err := ftx.DeleteChatRecallChunksByOrganizationID(ctx, organization.ID); err != nil {
			return xerrors.Errorf("delete excerpts: %w", err)
		}
		return nil
	}, nil)
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error turning off organization chat recall.",
			Detail:  err.Error(),
		})
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

func (api *API) authorizeForkChatRecallUpdate(rw http.ResponseWriter, r *http.Request, organization database.Organization) bool {
	object := rbac.ResourceChatModelConfig.InOrg(organization.ID)
	if api.Authorize(r, policy.ActionUpdate, object) {
		return true
	}
	if api.Authorize(r, policy.ActionRead, object) {
		httpapi.Forbidden(rw)
	} else {
		httpapi.ResourceNotFound(rw)
	}
	return false
}

func convertForkChatRecall(row forkdb.ChatRecallSetting) codersdk.ForkChatRecall {
	return codersdk.ForkChatRecall{Settings: &codersdk.ForkChatRecallSettings{
		AIProviderID:   row.AIProviderID,
		EmbeddingModel: row.EmbeddingModel,
	}}
}
