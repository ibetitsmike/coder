package codersdk

import (
	"context"
	"net/http"
)

// This file is fork code: it holds the settings of the fork-workspace-reuse
// experiment.

// ChatWorkspaceReusePolicy is the deployment setting for chats that use an
// existing workspace.
type ChatWorkspaceReusePolicy struct {
	// RequireConfirmation makes every chat ask before it uses an existing
	// workspace. The choice of a user then has no effect.
	RequireConfirmation bool `json:"require_confirmation"`
}

// ChatWorkspaceReuseSettings is the choice of one user.
type ChatWorkspaceReuseSettings struct {
	// SkipConfirmation lets a chat use a workspace of the user without a
	// question, in a turn that the user started with a message.
	SkipConfirmation bool `json:"skip_confirmation"`
}

// ChatWorkspaceReusePolicy returns the deployment setting.
func (c *Client) ChatWorkspaceReusePolicy(ctx context.Context) (ChatWorkspaceReusePolicy, error) {
	return requestJSON[ChatWorkspaceReusePolicy](ctx, c, http.MethodGet, "/api/v2/chats/fork/config/workspace-reuse", http.StatusOK, nil)
}

// UpdateChatWorkspaceReusePolicy replaces the deployment setting.
func (c *Client) UpdateChatWorkspaceReusePolicy(ctx context.Context, req ChatWorkspaceReusePolicy) error {
	return requestNoContent(ctx, c, http.MethodPut, "/api/v2/chats/fork/config/workspace-reuse", req)
}

// ChatWorkspaceReuseSettings returns the choice of the caller.
func (c *Client) ChatWorkspaceReuseSettings(ctx context.Context) (ChatWorkspaceReuseSettings, error) {
	return requestJSON[ChatWorkspaceReuseSettings](ctx, c, http.MethodGet, "/api/v2/chats/fork/config/user-workspace-reuse", http.StatusOK, nil)
}

// UpdateChatWorkspaceReuseSettings replaces the choice of the caller.
func (c *Client) UpdateChatWorkspaceReuseSettings(ctx context.Context, req ChatWorkspaceReuseSettings) error {
	return requestNoContent(ctx, c, http.MethodPut, "/api/v2/chats/fork/config/user-workspace-reuse", req)
}
