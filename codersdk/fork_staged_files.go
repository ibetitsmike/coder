package codersdk

// This file is fork code: it holds the staged file policy types of the
// fork-staged-attachments experiment, so upstream's chats.go stays
// untouched.

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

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

// ForkChatStagedFileState is the state of a staged chat attachment.
type ForkChatStagedFileState string

const (
	ForkChatStagedFileStateUploading  ForkChatStagedFileState = "uploading"
	ForkChatStagedFileStateStaged     ForkChatStagedFileState = "staged"
	ForkChatStagedFileStateQueued     ForkChatStagedFileState = "queued"
	ForkChatStagedFileStatePending    ForkChatStagedFileState = "pending"
	ForkChatStagedFileStateDelivering ForkChatStagedFileState = "delivering"
	ForkChatStagedFileStateDelivered  ForkChatStagedFileState = "delivered"
	ForkChatStagedFileStateFailed     ForkChatStagedFileState = "failed"
)

// ForkChatStagedFile is a chat attachment that the server holds until the
// chat has a workspace. It never carries the bytes of the file.
type ForkChatStagedFile struct {
	ID     uuid.UUID `json:"id" format:"uuid"`
	ChatID uuid.UUID `json:"chat_id" format:"uuid"`
	// UploadID is the client upload ID that stored the file, if any.
	UploadID      *uuid.UUID              `json:"upload_id,omitempty" format:"uuid"`
	Name          string                  `json:"name"`
	MediaType     string                  `json:"media_type"`
	SizeBytes     int64                   `json:"size_bytes"`
	ReceivedBytes int64                   `json:"received_bytes"`
	State         ForkChatStagedFileState `json:"state" enums:"uploading,staged,queued,pending,delivering,delivered,failed"`
	// Error is why the last delivery failed.
	Error string `json:"error,omitempty"`
	// DeliveredPath is where the file is in the workspace once delivered.
	DeliveredPath string    `json:"delivered_path,omitempty"`
	CreatedAt     time.Time `json:"created_at" format:"date-time"`
	// ExpiresAt is when an undelivered file is deleted.
	ExpiresAt time.Time `json:"expires_at" format:"date-time"`
}

// ForkStagedFileUploadIDHeader names the logical upload of a staged file
// request, so the server can tell a retry from a new file.
const ForkStagedFileUploadIDHeader = "Coder-Fork-Upload-Id"

// UploadForkChatStagedFile stages size bytes of rd for the chat. rd must
// hold exactly size bytes.
func (c *Client) UploadForkChatStagedFile(ctx context.Context, chatID uuid.UUID, contentType, filename string, size int64, rd io.Reader) (ForkChatStagedFile, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/%s/staged-files", chatID)
	return requestJSON[ForkChatStagedFile](ctx, c, http.MethodPost, path, http.StatusCreated, rd, stagedFileUploadRequest(contentType, filename, size))
}

// UploadForkChatStagedFileWithID stages size bytes of rd for the chat as the
// logical upload uploadID. A retry with the same uploadID returns the file
// that an earlier request stored and sends no new file.
func (c *Client) UploadForkChatStagedFileWithID(ctx context.Context, chatID, uploadID uuid.UUID, contentType, filename string, size int64, rd io.Reader) (ForkChatStagedFile, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/%s/staged-files", chatID)
	res, err := c.Request(ctx, http.MethodPost, path, rd, stagedFileUploadRequest(contentType, filename, size), func(r *http.Request) {
		r.Header.Set(ForkStagedFileUploadIDHeader, uploadID.String())
	})
	if err != nil {
		return ForkChatStagedFile{}, err
	}
	if res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusOK {
		// ReadBodyAsError closes the body.
		return ForkChatStagedFile{}, ReadBodyAsError(res)
	}
	defer res.Body.Close()
	var file ForkChatStagedFile
	return file, ReadBodyAsJSON(res, &file)
}

// CancelForkChatStagedFileUpload ends the logical upload uploadID and
// deletes the file that it stored. Later uploads with uploadID fail.
func (c *Client) CancelForkChatStagedFileUpload(ctx context.Context, chatID, uploadID uuid.UUID) error {
	path := fmt.Sprintf("/api/v2/chats/fork/%s/staged-files/uploads/%s", chatID, uploadID)
	return requestNoContent(ctx, c, http.MethodDelete, path, nil)
}

func stagedFileUploadRequest(contentType, filename string, size int64) RequestOption {
	return func(r *http.Request) {
		r.ContentLength = size
		if size == 0 {
			r.Body = http.NoBody
		}
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		} else {
			r.Header.Del("Content-Type")
		}
		if filename != "" {
			r.Header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
		}
	}
}

// ForkChatStagedFiles lists the staged attachments of a chat.
func (c *Client) ForkChatStagedFiles(ctx context.Context, chatID uuid.UUID) ([]ForkChatStagedFile, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/%s/staged-files", chatID)
	return requestJSON[[]ForkChatStagedFile](ctx, c, http.MethodGet, path, http.StatusOK, nil)
}

// DeleteForkChatStagedFile cancels a staged attachment and releases its
// bytes.
func (c *Client) DeleteForkChatStagedFile(ctx context.Context, chatID, stagedFileID uuid.UUID) error {
	path := fmt.Sprintf("/api/v2/chats/fork/%s/staged-files/%s", chatID, stagedFileID)
	return requestNoContent(ctx, c, http.MethodDelete, path, nil)
}

// RetryForkChatStagedFile returns a staged attachment whose delivery failed
// to the files that wait for delivery.
func (c *Client) RetryForkChatStagedFile(ctx context.Context, chatID, stagedFileID uuid.UUID) (ForkChatStagedFile, error) {
	path := fmt.Sprintf("/api/v2/chats/fork/%s/staged-files/%s/retry", chatID, stagedFileID)
	return requestJSON[ForkChatStagedFile](ctx, c, http.MethodPost, path, http.StatusOK, nil)
}

// ChatMessagePartTypeForkStagedFile is a user message part that names a
// staged attachment. The model sees only a note that the file is on its way.
const ChatMessagePartTypeForkStagedFile ChatMessagePartType = "fork-staged-file"

// ChatInputPartTypeForkStagedFile attaches a staged file, named by FileID,
// to a user message.
const ChatInputPartTypeForkStagedFile ChatInputPartType = "fork-staged-file"

// ChatMessageForkStagedFile builds a fork-staged-file chat message part.
func ChatMessageForkStagedFile(stagedFileID uuid.UUID, name string) ChatMessagePart {
	return ChatMessagePart{
		Type:   ChatMessagePartTypeForkStagedFile,
		FileID: uuid.NullUUID{UUID: stagedFileID, Valid: true},
		Name:   name,
	}
}
