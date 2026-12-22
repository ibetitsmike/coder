package coderd

import (
	"context"
	"errors"
	"net/http"

	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

// forkRejectInvalidToolResultsMessage writes 400 when a tool results request
// names a non-positive assistant message ID and reports whether it wrote.
func forkRejectInvalidToolResultsMessage(ctx context.Context, rw http.ResponseWriter, req codersdk.SubmitToolResultsRequest) bool {
	if req.AssistantMessageID == nil || *req.AssistantMessageID > 0 {
		return false
	}
	httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
		Message: "Invalid assistant_message_id.",
		Detail:  "assistant_message_id must be a positive message ID when it is set.",
	})
	return true
}

// forkWriteToolResultsMessageMismatch writes 409 when the submission names
// an assistant message other than the one its results would answer, and
// reports whether it wrote. It does not name the current message, which may
// be hidden from the client.
func forkWriteToolResultsMessageMismatch(ctx context.Context, rw http.ResponseWriter, err error) bool {
	if !errors.Is(err, chatstate.ErrToolResultsMessageMismatch) {
		return false
	}
	httpapi.Write(ctx, rw, http.StatusConflict, codersdk.Response{
		Message: "Tool results answer another assistant message.",
		Detail:  "The chat moved past the assistant message named by assistant_message_id. Reload the pending tool calls and submit results for the current step.",
	})
	return true
}

// forkWriteClientPendingConflict writes 409 when a submission for a client
// pending call lost to a close or cannot answer the call, and reports
// whether it wrote. The response holds no error detail, so it never carries
// the args of the call.
func forkWriteClientPendingConflict(ctx context.Context, rw http.ResponseWriter, err error) bool {
	var message string
	switch {
	case errors.Is(err, chatd.ErrForkCLIClientPendingClosed):
		message = "The pending tool call was closed before its result was recorded."
	case errors.Is(err, chatd.ErrForkClientPendingUnavailable):
		message = "The pending tool call cannot be answered."
	default:
		return false
	}
	httpapi.Write(ctx, rw, http.StatusConflict, codersdk.Response{Message: message})
	return true
}
