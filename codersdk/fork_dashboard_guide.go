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
	// GuideID is the catalog guide that walks the user through the answer,
	// or empty when no guide fits.
	GuideID ForkDashboardGuideID `json:"guide_id,omitempty"`
}

// ForkDashboardGuideAsk answers a how-to question with a chat model of the
// organization. It creates no chat and binds no workspace.
func (c *Client) ForkDashboardGuideAsk(ctx context.Context, organizationID uuid.UUID, req ForkDashboardGuideAskRequest) (ForkDashboardGuideAskResponse, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/organizations/%s/dashboard-guide/ask", organizationID)
	return requestJSON[ForkDashboardGuideAskResponse](ctx, c, http.MethodPost, path, http.StatusOK, req)
}
