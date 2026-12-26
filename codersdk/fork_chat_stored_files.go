package codersdk

// This file is fork code: it holds the API types of the
// fork-chat-stored-files experiment.

import (
	"context"
	"net/http"
)

const (
	// DefaultForkChatStoredFileMaxBytes is the maximum size of a stored
	// chat file when no admin has set one.
	DefaultForkChatStoredFileMaxBytes = 50 << 20
	// ForkChatStoredFileMaxBytesCeiling is the highest maximum an admin can
	// set. The server holds a whole upload in memory.
	ForkChatStoredFileMaxBytesCeiling = 100 << 20
)

// ForkChatStoredFilesConfig is the deployment setting for chat files that the
// model cannot read.
type ForkChatStoredFilesConfig struct {
	// MaxBytes is the maximum size of one file. It does not lower the 10 MiB
	// limit of files that the model can read.
	MaxBytes int64 `json:"max_bytes" example:"52428800"`
}

// ForkChatStoredFilesConfig returns the stored chat files setting.
func (c *Client) ForkChatStoredFilesConfig(ctx context.Context) (ForkChatStoredFilesConfig, error) {
	return requestJSON[ForkChatStoredFilesConfig](ctx, c, http.MethodGet, "/api/v2/chats/fork/config/stored-files", http.StatusOK, nil)
}

// UpdateForkChatStoredFilesConfig replaces the stored chat files setting.
func (c *Client) UpdateForkChatStoredFilesConfig(ctx context.Context, req ForkChatStoredFilesConfig) error {
	return requestNoContent(ctx, c, http.MethodPut, "/api/v2/chats/fork/config/stored-files", req)
}
