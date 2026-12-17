package chatprompt

// This file is fork code for the fork-staged-attachments experiment.

import (
	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"

	"github.com/coder/coder/v2/codersdk"
)

// ForkStagedFileNote is the model text of a fork-staged-file part. The file
// may never reach the workspace, so the note names no file, ID or path. A
// later message gives the workspace path once the file is delivered.
const ForkStagedFileNote = "[The user attached a file for the workspace. A later message gives its workspace path if the file is delivered.]"

// ForkStagedFileDeliveryNote opens the message from Coder that gives the
// workspace path of a delivered staged file.
const ForkStagedFileDeliveryNote = "[Coder copied a file that the user attached to the workspace. This message comes from Coder, not from the user.]"

// ForkStagedFileDeliveryContent is the content of the message from Coder
// that gives the workspace path of a delivered staged file.
func ForkStagedFileDeliveryContent(workspaceID uuid.UUID, path, name string, size int64, mediaType string) (pqtype.NullRawMessage, error) {
	return MarshalParts([]codersdk.ChatMessagePart{
		codersdk.ChatMessageText(ForkStagedFileDeliveryNote),
		codersdk.ChatMessageWorkspaceFileReference(workspaceID, path, name, size, mediaType),
	})
}
