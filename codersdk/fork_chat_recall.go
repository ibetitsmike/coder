package codersdk

// This file is fork code: it holds the organization setting of the
// fork-chat-recall experiment, so upstream's chats.go stays untouched.

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/uuid"
)

// ForkChatRecallSettings is the embedding model that indexes the chats of an
// organization for recall.
type ForkChatRecallSettings struct {
	// AIProviderID is the AI provider that serves the model. It must have the
	// OpenAI API.
	AIProviderID uuid.UUID `json:"ai_provider_id" format:"uuid"`
	// EmbeddingModel is the name of the model at the provider. Changing it
	// indexes every chat again.
	EmbeddingModel string `json:"embedding_model"`
}

// ForkChatRecall is whether and how an organization indexes its chats.
type ForkChatRecall struct {
	// Settings is null while recall is off, which is the default.
	Settings *ForkChatRecallSettings `json:"settings"`
}

func forkChatRecallPath(organizationID uuid.UUID) string {
	return fmt.Sprintf("/api/v2/chats/fork/organizations/%s/recall", organizationID)
}

// ForkChatRecall returns the recall setting of an organization.
func (c *Client) ForkChatRecall(ctx context.Context, organizationID uuid.UUID) (ForkChatRecall, error) {
	return requestJSON[ForkChatRecall](ctx, c, http.MethodGet, forkChatRecallPath(organizationID), http.StatusOK, nil)
}

// UpdateForkChatRecall turns recall on for an organization, or changes its
// embedding model.
func (c *Client) UpdateForkChatRecall(ctx context.Context, organizationID uuid.UUID, req ForkChatRecallSettings) (ForkChatRecall, error) {
	return requestJSON[ForkChatRecall](ctx, c, http.MethodPut, forkChatRecallPath(organizationID), http.StatusOK, req)
}

// DeleteForkChatRecall turns recall off for an organization and deletes its
// index.
func (c *Client) DeleteForkChatRecall(ctx context.Context, organizationID uuid.UUID) error {
	return requestNoContent(ctx, c, http.MethodDelete, forkChatRecallPath(organizationID), nil)
}
