package codersdk

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/uuid"
)

// This file is fork code: it answers the workspace request of a chat
// (fork-workspace-reuse).

// ChatWorkspaceRequestAnswer answers the request_workspace call ToolCallID.
type ChatWorkspaceRequestAnswer struct {
	ToolCallID string `json:"tool_call_id" validate:"required"`
	Approve    bool   `json:"approve"`
}

// AnswerChatWorkspaceRequest approves or declines the pending request of the
// chat to use an existing workspace.
func (c *Client) AnswerChatWorkspaceRequest(ctx context.Context, chatID uuid.UUID, req ChatWorkspaceRequestAnswer) error {
	return requestNoContent(ctx, c, http.MethodPost, fmt.Sprintf("/api/v2/chats/fork/%s/workspace-request/answer", chatID), req)
}
