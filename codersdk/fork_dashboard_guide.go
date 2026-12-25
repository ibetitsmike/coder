package codersdk

// This file is fork code: the types of the fork-dashboard-guide experiment.

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/google/uuid"
)

// ForkDashboardGuideID names a guide, which walks the user through one existing
// dashboard flow. The model picks only from this catalog, never a control.
type ForkDashboardGuideID string

const (
	ForkDashboardGuideCreateWorkspace ForkDashboardGuideID = "create_workspace"
	ForkDashboardGuideStartChat       ForkDashboardGuideID = "start_chat"
	ForkDashboardGuideAddMCPServer    ForkDashboardGuideID = "add_mcp_server"
)

// ForkDashboardGuideIDs is the guide catalog, in display order.
var ForkDashboardGuideIDs = []ForkDashboardGuideID{
	ForkDashboardGuideCreateWorkspace,
	ForkDashboardGuideStartChat,
	ForkDashboardGuideAddMCPServer,
}

// Valid reports whether id is in the guide catalog.
func (id ForkDashboardGuideID) Valid() bool {
	return slices.Contains(ForkDashboardGuideIDs, id)
}

// ForkDashboardGuideMaxQuestionRunes is the longest question the guide takes.
const ForkDashboardGuideMaxQuestionRunes = 2000

// ForkDashboardGuideAskRequest is a how-to question about the dashboard.
type ForkDashboardGuideAskRequest struct {
	Question string `json:"question"`
}

// ForkDashboardGuideAskResponse answers a dashboard guide question.
type ForkDashboardGuideAskResponse struct {
	Answer string `json:"answer"`
	// GuideID is the catalog guide for the answer, or empty when none fits.
	GuideID ForkDashboardGuideID `json:"guide_id,omitempty"`
}

// ForkDashboardGuideConfirmRequest names a guide action the user confirmed and
// its exact target. It holds no secret form values.
type ForkDashboardGuideConfirmRequest struct {
	GuideID ForkDashboardGuideID `json:"guide_id"`
	// TemplateID is the template of a create_workspace action.
	TemplateID uuid.UUID `json:"template_id,omitempty" format:"uuid"`
	// Name is the workspace name of create_workspace, or the display name of
	// the server of add_mcp_server.
	Name string `json:"name,omitempty"`
	// URL is the server URL of add_mcp_server.
	URL string `json:"url,omitempty"`
}

// ForkDashboardGuideConfirm checks the user's current permissions for a
// confirmed guide action and audits the confirmation. It takes no action: the
// caller then takes it through the action's own endpoint.
func (c *Client) ForkDashboardGuideConfirm(ctx context.Context, organizationID uuid.UUID, req ForkDashboardGuideConfirmRequest) error {
	path := fmt.Sprintf("/api/v2/chats/fork/organizations/%s/dashboard-guide/confirm", organizationID)
	return requestNoContent(ctx, c, http.MethodPost, path, req)
}

// ForkDashboardGuideAsk answers a how-to question with a chat model of the
// organization. It creates no chat and binds no workspace.
func (c *Client) ForkDashboardGuideAsk(ctx context.Context, organizationID uuid.UUID, req ForkDashboardGuideAskRequest) (ForkDashboardGuideAskResponse, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/organizations/%s/dashboard-guide/ask", organizationID)
	return requestJSON[ForkDashboardGuideAskResponse](ctx, c, http.MethodPost, path, http.StatusOK, req)
}
