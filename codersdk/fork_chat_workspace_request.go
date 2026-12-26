package codersdk

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// This file is fork code: it reads and answers the workspace request of a
// chat (fork-workspace-reuse).

// ChatWorkspaceChoice is an existing workspace that a chat can use, as the
// server read it for the chat.
type ChatWorkspaceChoice struct {
	ID    uuid.UUID `json:"id" format:"uuid"`
	Name  string    `json:"name"`
	Owner string    `json:"owner"`
	// Shared is true when the workspace is not the chat owner's.
	Shared   bool            `json:"shared,omitempty"`
	Template string          `json:"template"`
	Status   WorkspaceStatus `json:"status"`
}

// ChatWorkspaceRequest is the request_workspace call that waits for the user.
type ChatWorkspaceRequest struct {
	ToolCallID string              `json:"tool_call_id"`
	Workspace  ChatWorkspaceChoice `json:"workspace"`
	CreatedAt  time.Time           `json:"created_at" format:"date-time"`
}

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
