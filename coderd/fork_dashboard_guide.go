package coderd

// This file is fork code: it serves the fork-dashboard-guide experiment.
// registerForkChatRoutes mounts the handlers.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpapi/httperror"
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
	if !forkDashboardGuideRequireMember(ctx, rw, org.ID) {
		return
	}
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

// forkDashboardGuideRequireMember writes 403 unless the caller is a member of
// the organization. createChat requires membership even of a site-wide role,
// so the guide requires it wherever it stands for starting a chat.
func forkDashboardGuideRequireMember(ctx context.Context, rw http.ResponseWriter, orgID uuid.UUID) bool {
	actor, ok := dbauthz.ActorFromContext(ctx)
	if !ok {
		httpapi.InternalServerError(rw, xerrors.New("no authorization actor in context"))
		return false
	}
	isMember, err := actor.HasOrganizationMembership(orgID)
	if err != nil {
		httpapi.InternalServerError(rw, xerrors.Errorf("check organization membership: %w", err))
		return false
	}
	if !isMember {
		httpapi.Write(ctx, rw, http.StatusForbidden, codersdk.Response{
			Message: "You are not a member of the specified organization.",
		})
		return false
	}
	return true
}

// forkDashboardGuideMaxServerNameRunes bounds the MCP server name a guide
// confirmation records.
const forkDashboardGuideMaxServerNameRunes = 256

// forkDashboardGuideMaxServerURLBytes keeps a very long host out of the
// audit entry. The MCP server endpoint has no limit of its own.
const forkDashboardGuideMaxServerURLBytes = 2048

// forkDashboardGuideMCPPaths are the only URL paths of a server that the
// guide adds: the usual Streamable HTTP and SSE endpoints.
var forkDashboardGuideMCPPaths = []string{"/mcp", "/sse"}

// @Summary Confirm a dashboard guide action
// @ID confirm-a-dashboard-guide-action
// @Description Checks the user's current permissions for a guide action the user confirmed, and audits the confirmation. It takes no action: the dashboard then takes it through the action's own endpoint.
// @Security CoderSessionToken
// @Accept json
// @Tags Chats
// @Param organization path string true "Organization ID" format(uuid)
// @Param request body codersdk.ForkDashboardGuideConfirmRequest true "Confirmed action"
// @Success 204
// @Router /api/v2/chats/fork/organizations/{organization}/dashboard-guide/confirm [post]
// @x-apidocgen {"skip": true}
func (api *API) postForkDashboardGuideConfirm(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	apiKey := httpmw.APIKey(r)
	org := httpmw.OrganizationParam(r)

	var req codersdk.ForkDashboardGuideConfirmRequest
	if !httpapi.ReadLimit(ctx, rw, r, forkDashboardGuideMaxRequestBytes, &req) {
		return
	}
	if !req.GuideID.Valid() {
		writeForkDashboardGuideInvalid(ctx, rw, "guide_id", "Name a guide of the catalog.")
		return
	}

	fa, commitAudit := api.initForkAudit(rw, r, "dashboard_guide_confirmation", string(req.GuideID))
	defer commitAudit()
	// The entry records a check, never the action. The action's own
	// endpoint audits the action when the dashboard takes it.
	fa.detail("executed", "false")
	// A name enters the entry only after it passed validation, so a refused
	// name, or a secret pasted as one, stays out of the audit log.
	fa.target(org, uuid.Nil, "")

	// Every check runs on this request, so a permission revoked since the
	// dashboard loaded denies the action.
	switch req.GuideID {
	case codersdk.ForkDashboardGuideCreateWorkspace:
		if req.TemplateID == uuid.Nil {
			writeForkDashboardGuideInvalid(ctx, rw, "template_id", "Name the template of the workspace.")
			return
		}
		fa.detail("template_id", req.TemplateID.String())
		if err := codersdk.NameValid(req.Name); err != nil {
			writeForkDashboardGuideInvalid(ctx, rw, "name", err.Error())
			return
		}
		fa.target(org, uuid.Nil, req.Name)
		template, err := api.preflightWorkspaceCreate(ctx, apiKey.UserID, workspaceOwner{ID: apiKey.UserID}, codersdk.CreateWorkspaceRequest{
			TemplateID: req.TemplateID,
			Name:       req.Name,
		})
		if err != nil {
			httperror.WriteResponseError(ctx, rw, err)
			return
		}
		if template.OrganizationID != org.ID {
			writeForkDashboardGuideInvalid(ctx, rw, "template_id", "The template belongs to another organization.")
			return
		}
		fa.detail("template_name", template.Name)
	case codersdk.ForkDashboardGuideStartChat:
		if !forkDashboardGuideRequireMember(ctx, rw, org.ID) {
			return
		}
		if !api.Authorize(r, policy.ActionCreate, rbac.ResourceChat.WithOwner(apiKey.UserID.String()).InOrg(org.ID)) {
			httpapi.Forbidden(rw)
			return
		}
	case codersdk.ForkDashboardGuideAddMCPServer:
		name := strings.TrimSpace(req.Name)
		if name == "" || utf8.RuneCountInString(name) > forkDashboardGuideMaxServerNameRunes {
			writeForkDashboardGuideInvalid(ctx, rw, "name", "Name the server in at most 256 characters.")
			return
		}
		// Postgres refuses a NUL in the jsonb of the audit row, which would
		// leave an approved confirmation without its entry.
		if strings.ContainsFunc(name, unicode.IsControl) {
			writeForkDashboardGuideInvalid(ctx, rw, "name", "Use no control characters in the server name.")
			return
		}
		fa.target(org, uuid.Nil, name)
		if len(req.URL) > forkDashboardGuideMaxServerURLBytes {
			writeForkDashboardGuideInvalid(ctx, rw, "url", "Use a URL of at most 2048 bytes.")
			return
		}
		serverURL, err := url.Parse(req.URL)
		if err != nil || (serverURL.Scheme != "http" && serverURL.Scheme != "https") || serverURL.Host == "" {
			writeForkDashboardGuideInvalid(ctx, rw, "url", "Use an http or https URL.")
			return
		}
		// Any part of the URL after the host may carry a secret, so the audit
		// keeps only the origin.
		fa.detail("url_origin", (&url.URL{Scheme: serverURL.Scheme, Host: serverURL.Host}).String())
		// The MCP server endpoint audits the whole URL, so the guide takes
		// only an origin and a fixed path, which carry no secret.
		if serverURL.User != nil || serverURL.Opaque != "" || strings.ContainsAny(req.URL, "?#") ||
			serverURL.RawPath != "" || !slices.Contains(forkDashboardGuideMCPPaths, serverURL.Path) {
			writeForkDashboardGuideInvalid(ctx, rw, "url", "The guide adds only an origin followed by /mcp or /sse, without credentials, query or fragment. Add other servers on the MCP servers page.")
			return
		}
		if !api.Authorize(r, policy.ActionCreate, rbac.ResourceMCPServerConfig.InOrg(org.ID)) {
			httpapi.Forbidden(rw)
			return
		}
	}
	rw.WriteHeader(http.StatusNoContent)
}

func writeForkDashboardGuideInvalid(ctx context.Context, rw http.ResponseWriter, field, detail string) {
	httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
		Message:     "Invalid dashboard guide action.",
		Validations: []codersdk.ValidationError{{Field: field, Detail: detail}},
	})
}
