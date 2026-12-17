package codersdk

// This file is fork code: it holds the staged file policy types of the
// fork-staged-attachments experiment, so upstream's chats.go stays
// untouched.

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
