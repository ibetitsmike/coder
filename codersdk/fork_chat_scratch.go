package codersdk

// This file is fork code: it holds the shared-workspace check of the
// fork-chat-scratch experiment, so upstream's chats.go stays untouched.

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/uuid"
)

// ForkWorkspaceActiveChats tells whether other chats are active on a
// workspace. It holds no chat IDs, titles or owners, so it reveals nothing
// about chats the caller cannot read.
type ForkWorkspaceActiveChats struct {
	// OtherActiveChats is true when an unarchived chat other than the
	// excluded one uses the workspace and has not finished: status running,
	// interrupting, requires_action or paused.
	OtherActiveChats bool `json:"other_active_chats"`
}

// ForkWorkspaceActiveChats reports whether chats other than excludeChatID
// are active on the workspace workspaceID. Pass uuid.Nil to exclude none.
func (c *Client) ForkWorkspaceActiveChats(ctx context.Context, workspaceID, excludeChatID uuid.UUID) (ForkWorkspaceActiveChats, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/workspaces/%s/active-chats", workspaceID)
	if excludeChatID != uuid.Nil {
		path += "?exclude_chat=" + excludeChatID.String()
	}
	return requestJSON[ForkWorkspaceActiveChats](ctx, c, http.MethodGet, path, http.StatusOK, nil)
}
