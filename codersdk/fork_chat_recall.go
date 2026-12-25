package codersdk

// This file is fork code: it holds the API of the fork-chat-recall experiment,
// so upstream's chats.go stays untouched.

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// ForkChatRecallSettings is the embedding model that indexes the chats of an
// organization for recall.
type ForkChatRecallSettings struct {
	// AIProviderID is the AI provider that serves the model. It must have the
	// OpenAI API. Changing it indexes every chat again.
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

// ForkChatRecallChat is a chat of the current user in the recall index, or one
// that the user took out of it.
type ForkChatRecallChat struct {
	ChatID    uuid.UUID `json:"chat_id" format:"uuid"`
	Title     string    `json:"title"`
	UpdatedAt time.Time `json:"updated_at" format:"date-time"`
	// Removed is true when the user took the chat out of the index. The chat
	// then has no excerpts and gets no new ones.
	Removed      bool  `json:"removed"`
	ExcerptCount int64 `json:"excerpt_count"`
}

// ForkChatRecallChats is a page of the chats of the current user in the recall
// index of an organization and of those the user took out of it, the most
// recently used first.
type ForkChatRecallChats struct {
	// Enabled is false while recall is off for the organization.
	Enabled bool `json:"enabled"`
	// Count is the number of chats on all pages. It is 0 for a page past the
	// last one.
	Count int64                `json:"count"`
	Chats []ForkChatRecallChat `json:"chats"`
}

// ForkChatRecallExcerpt is one stored excerpt of a chat.
type ForkChatRecallExcerpt struct {
	ID        int64     `json:"id"`
	StartedAt time.Time `json:"started_at" format:"date-time"`
	EndedAt   time.Time `json:"ended_at" format:"date-time"`
	Content   string    `json:"content"`
}

// UpdateForkChatRecallChatRequest takes a chat out of the recall index or puts
// it back.
type UpdateForkChatRecallChatRequest struct {
	Removed bool `json:"removed"`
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

// ForkChatRecallChats returns a page of the current user's chats in the recall
// index of an organization.
func (c *Client) ForkChatRecallChats(ctx context.Context, organizationID uuid.UUID, page Pagination) (ForkChatRecallChats, error) {
	return requestJSON[ForkChatRecallChats](ctx, c, http.MethodGet, forkChatRecallPath(organizationID)+"/chats", http.StatusOK, nil, page.asRequestOption())
}

// ForkChatRecallExcerpts returns a page of the stored excerpts of a chat, in
// the order of the conversation.
func (c *Client) ForkChatRecallExcerpts(ctx context.Context, chatID uuid.UUID, page Pagination) ([]ForkChatRecallExcerpt, error) {
	return requestJSON[[]ForkChatRecallExcerpt](ctx, c, http.MethodGet, fmt.Sprintf("/api/v2/chats/fork/%s/recall", chatID), http.StatusOK, nil, page.asRequestOption())
}

// UpdateForkChatRecallChat takes a chat out of the recall index, which deletes
// its excerpts, or puts it back.
func (c *Client) UpdateForkChatRecallChat(ctx context.Context, chatID uuid.UUID, req UpdateForkChatRecallChatRequest) error {
	return requestNoContent(ctx, c, http.MethodPut, fmt.Sprintf("/api/v2/chats/fork/%s/recall", chatID), req)
}
