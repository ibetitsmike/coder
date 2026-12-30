package coderd

// This file is fork code: it turns an inline-comment input part into the
// stored inline-comment part, as docs/fork/versioned-message-parts.md
// describes. createChatInputFromParts calls it on one hook line, and the
// chat routes mount forkInlineCommentGate on another. The server accepts the
// input only while the fork-versioned-parts experiment is on.

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/db2sdk"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/codersdk"
)

type forkInlineCommentsKey struct{}

// forkInlineCommentGate marks the context of a chat request when the
// fork-versioned-parts experiment is on. forkInlineCommentInput refuses
// inline-comment input without the mark, so a server with the experiment off
// accepts no new input, and a caller outside the chat routes gets none. It
// marks the fork-chat-stored-files experiment too, for forkStoredChatFilePart.
func (api *API) forkInlineCommentGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if api.Experiments.Enabled(codersdk.ExperimentForkVersionedParts) {
			r = r.WithContext(context.WithValue(r.Context(), forkInlineCommentsKey{}, true))
		}
		if api.Experiments.Enabled(codersdk.ExperimentForkChatStoredFiles) {
			r = r.WithContext(context.WithValue(r.Context(), forkStoredFilesKey{}, true))
		}
		next.ServeHTTP(rw, r)
	})
}

// forkInlineCommentInput builds the inline-comment part of input part. The
// quoted message must be a reply of the assistant in chat that the user can
// see, and the part index must name one of its text parts as the API returns
// them. The server does not compare the quote with the source text: the
// quote is the rendered text the user selected, which differs from the
// Markdown that the part stores.
func forkInlineCommentInput(
	ctx context.Context,
	db database.Store,
	chatID uuid.UUID,
	part codersdk.ChatInputPart,
	field string,
) (codersdk.ChatMessagePart, *codersdk.Response) {
	invalid := func(detail string) (codersdk.ChatMessagePart, *codersdk.Response) {
		return codersdk.ChatMessagePart{}, &codersdk.Response{
			Message: "Invalid input part.",
			Detail:  fmt.Sprintf("%s.%s", field, detail),
		}
	}
	if on, _ := ctx.Value(forkInlineCommentsKey{}).(bool); !on {
		return invalid("inline-comment parts need the fork-versioned-parts experiment.")
	}
	if part.InlineComment == nil {
		return invalid("inline_comment is required for inline-comment parts.")
	}
	if chatID == uuid.Nil {
		return invalid("inline-comment requires an existing chat.")
	}
	payload := *part.InlineComment
	built, err := codersdk.NewChatInlineCommentPart(payload)
	if err != nil {
		return invalid("inline_comment is invalid: " + err.Error() + ".")
	}
	msg, err := db.GetChatMessageByID(ctx, payload.SourceMessageID)
	if err != nil && !httpapi.Is404Error(err) {
		return codersdk.ChatMessagePart{}, &codersdk.Response{
			Message: "Internal error.",
			Detail:  fmt.Sprintf("Failed to retrieve the source message of %s.", field),
		}
	}
	if err != nil || msg.ChatID != chatID || msg.Deleted ||
		msg.Role != database.ChatMessageRoleAssistant ||
		msg.Visibility == database.ChatMessageVisibilityModel {
		return invalid("inline_comment.source_message_id must name a reply of the assistant in this chat.")
	}
	content := db2sdk.ChatMessage(msg).Content
	if payload.SourcePartIndex >= len(content) || content[payload.SourcePartIndex].Type != codersdk.ChatMessagePartTypeText {
		return invalid("inline_comment.source_part_index must name a text part of the source message.")
	}
	return built, nil
}
