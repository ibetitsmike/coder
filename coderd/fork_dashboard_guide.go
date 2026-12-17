package coderd

// This file is fork code: it serves the fork-dashboard-guide experiment.
// registerForkChatRoutes mounts the handlers.

import (
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"cdr.dev/slog/v3"

	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
)

// forkDashboardGuideMaxRequestBytes fits the longest question, JSON escaped.
const forkDashboardGuideMaxRequestBytes = 32 << 10

// @Summary Ask the dashboard guide a how-to question
// @ID ask-the-dashboard-guide-a-how-to-question
// @Description Answers a how-to question about the dashboard with the organization's chat model. It creates no chat and binds no workspace.
// @Security CoderSessionToken
// @Accept json
// @Produce json
// @Tags Chats
// @Param organization path string true "Organization ID" format(uuid)
// @Param request body codersdk.ForkDashboardGuideAskRequest true "Question"
// @Success 200 {object} codersdk.ForkDashboardGuideAskResponse
// @Router /api/v2/chats/fork/organizations/{organization}/dashboard-guide/ask [post]
// @x-apidocgen {"skip": true}
func (api *API) postForkDashboardGuideAsk(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	apiKey := httpmw.APIKey(r)
	org := httpmw.OrganizationParam(r)

	if !api.requireChatDaemon(ctx, rw) {
		return
	}
	// The guide spends chat model tokens, so only a user who may start a
	// chat in the organization may ask it.
	if !api.Authorize(r, policy.ActionCreate, rbac.ResourceChat.WithOwner(apiKey.UserID.String()).InOrg(org.ID)) {
		httpapi.Forbidden(rw)
		return
	}

	var req codersdk.ForkDashboardGuideAskRequest
	if !httpapi.ReadLimit(ctx, rw, r, forkDashboardGuideMaxRequestBytes, &req) {
		return
	}
	question := strings.TrimSpace(req.Question)
	if question == "" || utf8.RuneCountInString(question) > codersdk.ForkDashboardGuideMaxQuestionRunes {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message: "Invalid dashboard guide question.",
			Validations: []codersdk.ValidationError{{
				Field:  "question",
				Detail: "Ask a question of at most 2000 characters.",
			}},
		})
		return
	}

	resp, err := api.chatDaemon.AnswerDashboardGuide(ctx, apiKey.UserID, org.ID, question)
	if err != nil {
		if errors.Is(err, chatd.ErrNoDefaultChatModelConfig) {
			writeNoLocalChatModelResponse(ctx, rw)
			return
		}
		if maybeWriteChatUsageLimitError(ctx, rw, err) {
			return
		}
		api.Logger.Warn(ctx, "dashboard guide answer failed", slog.Error(err))
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Failed to answer the dashboard guide question.",
		})
		return
	}
	httpapi.Write(ctx, rw, http.StatusOK, resp)
}
