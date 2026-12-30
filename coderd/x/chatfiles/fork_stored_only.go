package chatfiles

import "github.com/coder/coder/v2/codersdk"

// IsStoredOnly reports whether a chat file can only be kept and downloaded:
// its type is not a prompt input type, or it is over the size limit of prompt
// input. Its bytes never go into a prompt and it is never served inline. The
// fork-chat-stored-files experiment lets users upload such files.
func IsStoredOnly(mediaType string, sizeBytes int64) bool {
	return !IsAllowedPromptInputMediaType(mediaType) || sizeBytes > codersdk.MaxChatFileSizeBytes
}
