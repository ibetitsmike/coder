package coderd

// This file is fork code: it serves the fork-chat-recall experiment's
// organization setting and what the index holds of a user's chats.

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbtime"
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

const (
	defaultForkRecallPageSize = 25
	maxForkRecallPageSize     = 100
)

// @Summary Get organization chat recall setting
// @ID get-organization-chat-recall-setting
// @Description Returns the AI provider and the embedding model that index the chats of the organization for recall, or null settings while recall is off. Use it to check whether recall is on.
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
// @Description Turns recall on for the organization, or changes its provider and embedding model, which indexes its chats again.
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

// @Summary List my chats in the recall index
// @ID list-my-chats-in-the-recall-index
// @Description Includes the chats that the user took out of the index.
// @Security CoderSessionToken
// @Tags Chats
// @Produce json
// @Param organization path string true "Organization ID" format(uuid)
// @Param limit query int false "Page limit, at most 100"
// @Param offset query int false "Page offset"
// @Success 200 {object} codersdk.ForkChatRecallChats
// @Router /api/v2/chats/fork/organizations/{organization}/recall/chats [get]
func (api *API) forkChatRecallChats(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	organization := httpmw.OrganizationParam(r)
	limit, offset, ok := parseForkRecallPage(rw, r)
	if !ok {
		return
	}
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	//nolint:gocritic // Members can't read the setting, but may know whether
	// their chats are indexed.
	_, err = fdb.GetChatRecallSettings(dbauthz.AsChatd(ctx), organization.ID)
	enabled := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error fetching organization chat recall setting.",
			Detail:  err.Error(),
		})
		return
	}
	rows, err := fdb.ListChatRecallChats(ctx, forkdb.ListChatRecallChatsParams{
		OwnerID:        httpmw.APIKey(r).UserID,
		OrganizationID: organization.ID,
		OffsetVal:      offset,
		LimitVal:       limit,
	})
	if httpapi.Is404Error(err) {
		httpapi.ResourceNotFound(rw)
		return
	}
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error listing the chats in the recall index.",
			Detail:  err.Error(),
		})
		return
	}
	resp := codersdk.ForkChatRecallChats{Enabled: enabled, Chats: make([]codersdk.ForkChatRecallChat, len(rows))}
	for i, row := range rows {
		resp.Count = row.TotalCount
		resp.Chats[i] = codersdk.ForkChatRecallChat{
			ChatID:       row.ChatID,
			Title:        row.Title,
			UpdatedAt:    row.UpdatedAt,
			Removed:      row.Removed,
			ExcerptCount: row.ExcerptCount,
		}
	}
	httpapi.Write(ctx, rw, http.StatusOK, resp)
}

// @Summary List the recall excerpts of a chat
// @ID list-the-recall-excerpts-of-a-chat
// @Description Returns the text that the recall index holds of the chat, in the order of the conversation. Use it to see what later chats can find.
// @Security CoderSessionToken
// @Tags Chats
// @Produce json
// @Param chat path string true "Chat ID" format(uuid)
// @Param limit query int false "Page limit, at most 100"
// @Param offset query int false "Page offset"
// @Success 200 {array} codersdk.ForkChatRecallExcerpt
// @Router /api/v2/chats/fork/{chat}/recall [get]
func (api *API) forkChatRecallExcerpts(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	limit, offset, ok := parseForkRecallPage(rw, r)
	if !ok {
		return
	}
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		httpapi.InternalServerError(rw, err)
		return
	}
	rows, err := fdb.ListChatRecallExcerpts(ctx, forkdb.ListChatRecallExcerptsParams{
		ChatID:    httpmw.ChatParam(r).ID,
		OffsetVal: offset,
		LimitVal:  limit,
	})
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error listing the recall excerpts of the chat.",
			Detail:  err.Error(),
		})
		return
	}
	excerpts := make([]codersdk.ForkChatRecallExcerpt, len(rows))
	for i, row := range rows {
		excerpts[i] = codersdk.ForkChatRecallExcerpt{
			ID:        row.ID,
			StartedAt: row.StartedAt,
			EndedAt:   row.EndedAt,
			Content:   row.Content,
		}
	}
	httpapi.Write(ctx, rw, http.StatusOK, excerpts)
}

// @Summary Take a chat out of the recall index or put it back
// @ID take-a-chat-out-of-the-recall-index-or-put-it-back
// @Description Taking a chat out deletes its excerpts. The chat stays.
// @Security CoderSessionToken
// @Tags Chats
// @Accept json
// @Param chat path string true "Chat ID" format(uuid)
// @Param request body codersdk.UpdateForkChatRecallChatRequest true "Request body"
// @Success 204
// @Router /api/v2/chats/fork/{chat}/recall [put]
func (api *API) putForkChatRecallChat(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat := httpmw.ChatParam(r)
	if !api.Authorize(r, policy.ActionUpdate, chat) {
		httpapi.ResourceNotFound(rw)
		return
	}
	var req codersdk.UpdateForkChatRecallChatRequest
	if !httpapi.Read(ctx, rw, r, &req) {
		return
	}
	if chat.ParentChatID.Valid {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message: "Subagent chats are never in the recall index.",
		})
		return
	}
	err := forkdb.InTx(api.Database, func(_ database.Store, ftx forkdb.Store) error {
		if err := ftx.SetChatRecallRemoved(ctx, forkdb.SetChatRecallRemovedParams{
			ChatID:  chat.ID,
			Removed: req.Removed,
			Now:     dbtime.Now(),
		}); err != nil {
			return xerrors.Errorf("update index entry: %w", err)
		}
		if !req.Removed {
			return nil
		}
		if err := ftx.DeleteChatRecallChunksByChatID(ctx, chat.ID); err != nil {
			return xerrors.Errorf("delete excerpts: %w", err)
		}
		return nil
	}, nil)
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Internal error updating the chat in the recall index.",
			Detail:  err.Error(),
		})
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

func parseForkRecallPage(rw http.ResponseWriter, r *http.Request) (limit, offset int32, ok bool) {
	page, ok := ParsePagination(rw, r)
	if !ok {
		return 0, 0, false
	}
	if page.Limit == 0 {
		page.Limit = defaultForkRecallPageSize
	}
	//nolint:gosec // ParsePagination accepts only values that fit an int32.
	return int32(min(page.Limit, maxForkRecallPageSize)), int32(page.Offset), true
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
