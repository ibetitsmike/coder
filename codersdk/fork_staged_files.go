package codersdk

// This file is fork code: it holds the staged file policy types of the
// fork-staged-attachments experiment, so upstream's chats.go stays
// untouched.

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/uuid"
)

// ForkOrganizationStagedFilePolicy is the staged attachment policy of an
// organization. A nil limit, which is omitted from JSON, uses the built-in
// default. A media type is "type/subtype" or "type/*". A blocked type wins
// over an allowed one, and an empty allowed list allows every type.
type ForkOrganizationStagedFilePolicy struct {
	// MaxFileBytes is the largest staged file, at most 100 MiB.
	MaxFileBytes *int64 `json:"max_file_bytes,omitempty" example:"26214400"`
	// MaxChatBytes is the most bytes that one chat holds staged.
	MaxChatBytes *int64 `json:"max_chat_bytes,omitempty" example:"104857600"`
	// MaxChatFiles is the most files that one chat holds staged.
	MaxChatFiles *int32 `json:"max_chat_files,omitempty" example:"20"`
	// MaxOrganizationBytes is the most bytes that all chats of the
	// organization hold staged.
	MaxOrganizationBytes *int64 `json:"max_organization_bytes,omitempty" example:"524288000"`
	// RetentionSeconds is how long an undelivered file stays, from 1 hour
	// to 7 days.
	RetentionSeconds  *int32   `json:"retention_seconds,omitempty" example:"86400"`
	AllowedMediaTypes []string `json:"allowed_media_types"`
	BlockedMediaTypes []string `json:"blocked_media_types"`
}

// ForkStagedFilePolicyValues are the staged file limits in force.
type ForkStagedFilePolicyValues struct {
	MaxFileBytes         int64    `json:"max_file_bytes" example:"26214400"`
	MaxChatBytes         int64    `json:"max_chat_bytes" example:"104857600"`
	MaxChatFiles         int64    `json:"max_chat_files" example:"20"`
	MaxOrganizationBytes int64    `json:"max_organization_bytes" example:"524288000"`
	RetentionSeconds     int64    `json:"retention_seconds" example:"86400"`
	AllowedMediaTypes    []string `json:"allowed_media_types"`
	BlockedMediaTypes    []string `json:"blocked_media_types"`
}

// ForkOrganizationStagedFilePolicyResponse holds the staged file policy of
// an organization with the defaults and the limits in force.
type ForkOrganizationStagedFilePolicyResponse struct {
	// Organization holds the stored policy. A nil limit is unset.
	Organization ForkOrganizationStagedFilePolicy `json:"organization"`
	// Default holds the built-in limits.
	Default ForkStagedFilePolicyValues `json:"default"`
	// Effective holds the limits in force in the organization.
	Effective ForkStagedFilePolicyValues `json:"effective"`
}

// ForkOrganizationStagedFilePolicy returns the staged file policy of an
// organization with the default and effective limits.
func (c *Client) ForkOrganizationStagedFilePolicy(ctx context.Context, organizationID uuid.UUID) (ForkOrganizationStagedFilePolicyResponse, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/organizations/%s/staged-file-policy", organizationID)
	return requestJSON[ForkOrganizationStagedFilePolicyResponse](ctx, c, http.MethodGet, path, http.StatusOK, nil)
}

// UpdateForkOrganizationStagedFilePolicy replaces the staged file policy of
// an organization and returns the stored policy with the default and
// effective limits.
func (c *Client) UpdateForkOrganizationStagedFilePolicy(ctx context.Context, organizationID uuid.UUID, req ForkOrganizationStagedFilePolicy) (ForkOrganizationStagedFilePolicyResponse, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/organizations/%s/staged-file-policy", organizationID)
	return requestJSON[ForkOrganizationStagedFilePolicyResponse](ctx, c, http.MethodPut, path, http.StatusOK, req)
}
