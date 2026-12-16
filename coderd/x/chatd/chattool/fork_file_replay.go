package chattool

// This file is fork code: it builds the results of attach_file and
// propose_plan from a stored file, so a replayed call can return the file its
// first run stored without reading the workspace again. The results match the
// ones executeAttachFileTool and executeProposePlanTool build.

import (
	"context"
	"strings"

	"charm.land/fantasy"
)

// AttachFileResult is the result of an attach_file call of path that stored
// attachment, a file of size bytes.
func AttachFileResult(path string, attachment AttachmentMetadata, size int) fantasy.ToolResponse {
	return WithAttachments(toolResponse(map[string]any{
		"ok":         true,
		"path":       strings.TrimSpace(path),
		"file_id":    attachment.FileID.String(),
		"name":       attachment.Name,
		"media_type": attachment.MediaType,
		"size":       size,
	}), attachment)
}

// ProposePlanResult is the result of a propose_plan call of path that stored
// attachment.
func ProposePlanResult(path string, attachment AttachmentMetadata) fantasy.ToolResponse {
	return WithAttachments(toolResponse(map[string]any{
		"ok":         true,
		"path":       path,
		"kind":       "plan",
		"file_id":    attachment.FileID.String(),
		"media_type": attachment.MediaType,
	}), attachment)
}

// ProposePlanPath is the path a propose_plan call of path reads: the trimmed
// path, or in a plan turn with no path, the chat-specific plan path that
// planTurnPath resolves. planTurnPath is nil outside a plan turn.
func ProposePlanPath(
	ctx context.Context,
	path string,
	planTurnPath func(context.Context) (chatPath string, home string, err error),
) (string, error) {
	path = strings.TrimSpace(path)
	if planTurnPath == nil || path != "" {
		return path, nil
	}
	return resolvePlanTurnPath(ctx, planTurnPath)
}
