package chatd

// This file is fork code: the server keeps the inline-comment parts of a
// user message behind the fork-versioned-parts experiment, as
// docs/fork/versioned-message-parts.md describes. forkStampOrigins calls it.

import (
	"github.com/coder/coder/v2/codersdk"
)

// forkInlineComments returns the payloads of the inline-comment parts in
// parts, by index, before forkPlainParts turns them into text.
func forkInlineComments(parts []codersdk.ChatMessagePart) map[int]codersdk.ChatInlineCommentPayload {
	var comments map[int]codersdk.ChatInlineCommentPayload
	for i := range parts {
		payload, ok := codersdk.DecodeChatInlineComment(parts[i])
		if !ok {
			continue
		}
		if comments == nil {
			comments = make(map[int]codersdk.ChatInlineCommentPayload)
		}
		comments[i] = payload
	}
	return comments
}

// forkRestoreInlineComments rebuilds the inline-comment part of each payload
// that forkInlineComments returned, so the stored text is always the
// fallback of the payload. Only the user's parts reach it: coderd builds them
// from the user's input after it checks the source message, and a part of
// any other origin stays text. It keeps the part's other fields, such as its
// audience.
func forkRestoreInlineComments(parts []codersdk.ChatMessagePart, comments map[int]codersdk.ChatInlineCommentPayload) {
	for i, payload := range comments {
		built, err := codersdk.NewChatInlineCommentPart(payload)
		if err != nil {
			continue
		}
		parts[i].Text, parts[i].Kind, parts[i].KindVersion, parts[i].Payload = built.Text, built.Kind, built.KindVersion, built.Payload
	}
}
