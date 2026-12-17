package codersdk

// This file is fork code: it holds the workspace reuse confirmation policy of
// the fork-workspace-reuse experiment.

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/uuid"
)

// ForkOrganizationWorkspaceReusePolicy is the workspace reuse policy of an
// organization.
type ForkOrganizationWorkspaceReusePolicy struct {
	// RequireConfirmation makes every member confirm each attachment of an
	// existing workspace to a chat, whatever the member prefers.
	RequireConfirmation bool `json:"require_confirmation"`
}

// ForkMemberWorkspaceReusePreference is the request body that sets the
// workspace reuse preference of an organization member.
type ForkMemberWorkspaceReusePreference struct {
	// SkipConfirmation lets chats of the member attach an eligible
	// workspace without asking. It applies only while the organization does
	// not require confirmation.
	SkipConfirmation bool `json:"skip_confirmation"`
}

// ForkMemberWorkspaceReuseConfirmation is the confirmation policy that applies
// to the chats of an organization member.
type ForkMemberWorkspaceReuseConfirmation struct {
	// SkipRequested is true when the member opted out of confirmation.
	SkipRequested bool `json:"skip_requested"`
	// Mandated is true when the organization requires confirmation.
	Mandated bool `json:"mandated"`
	// RequireConfirmation is the policy in force: true unless the member
	// opted out and the organization does not require confirmation.
	RequireConfirmation bool `json:"require_confirmation"`
}

// ForkOrganizationWorkspaceReusePolicy returns the workspace reuse policy of
// an organization.
func (c *Client) ForkOrganizationWorkspaceReusePolicy(ctx context.Context, organizationID uuid.UUID) (ForkOrganizationWorkspaceReusePolicy, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/organizations/%s/workspace-reuse-policy", organizationID)
	return requestJSON[ForkOrganizationWorkspaceReusePolicy](ctx, c, http.MethodGet, path, http.StatusOK, nil)
}

// UpdateForkOrganizationWorkspaceReusePolicy replaces the workspace reuse
// policy of an organization.
func (c *Client) UpdateForkOrganizationWorkspaceReusePolicy(ctx context.Context, organizationID uuid.UUID, req ForkOrganizationWorkspaceReusePolicy) (ForkOrganizationWorkspaceReusePolicy, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/organizations/%s/workspace-reuse-policy", organizationID)
	return requestJSON[ForkOrganizationWorkspaceReusePolicy](ctx, c, http.MethodPut, path, http.StatusOK, req)
}

// ForkMemberWorkspaceReuse returns the confirmation policy of an organization
// member. user is a user ID, a username or "me".
func (c *Client) ForkMemberWorkspaceReuse(ctx context.Context, organizationID uuid.UUID, user string) (ForkMemberWorkspaceReuseConfirmation, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/organizations/%s/members/%s/workspace-reuse", organizationID, user)
	return requestJSON[ForkMemberWorkspaceReuseConfirmation](ctx, c, http.MethodGet, path, http.StatusOK, nil)
}

// UpdateForkMemberWorkspaceReuse sets the workspace reuse preference of an
// organization member and returns the confirmation policy in force. Only the
// member can change it.
func (c *Client) UpdateForkMemberWorkspaceReuse(ctx context.Context, organizationID uuid.UUID, user string, req ForkMemberWorkspaceReusePreference) (ForkMemberWorkspaceReuseConfirmation, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/organizations/%s/members/%s/workspace-reuse", organizationID, user)
	return requestJSON[ForkMemberWorkspaceReuseConfirmation](ctx, c, http.MethodPut, path, http.StatusOK, req)
}
