package codersdk

import (
	"encoding/json"
	"strings"
)

// ChatProtectedAnswerWithheld replaces the text of a question-answer part
// that indicates a secret answer but does not decode as a valid one.
const ChatProtectedAnswerWithheld = "A protected answer to an ask_user_question call was withheld."

// RedactProtectedChatPart returns the part as a reader may show it. A
// question-answer part that indicates a secret answer never keeps its stored
// text or body: a valid secret answer gets the server-defined report, and any
// other part that indicates one, such as an unknown version, a malformed
// payload or a secret answer that is also declined, gets
// ChatProtectedAnswerWithheld and no payload. Every other part is returned
// unchanged. Readers call it before they fall back to text, whether or not
// the experiment is on.
func RedactProtectedChatPart(p ChatMessagePart) ChatMessagePart {
	if !indicatesSecretAnswer(p) {
		return p
	}
	if payload, ok := DecodeChatQuestionAnswer(p); ok {
		if part, err := NewChatQuestionAnswerPart(ChatQuestionAnswerPayload{ToolCallID: payload.ToolCallID, Secret: true}); err == nil {
			part.Origin = p.Origin
			part.Audience = p.Audience
			part.ProviderMetadata = p.ProviderMetadata
			return part
		}
	}
	return ChatMessagePart{
		Type:     ChatMessagePartTypeText,
		Text:     ChatProtectedAnswerWithheld,
		Origin:   p.Origin,
		Audience: p.Audience,
	}
}

// indicatesSecretAnswer reports whether a question-answer part may hold a
// secret answer: its payload doesn't parse as an object, or it has a secret
// field that isn't false or null. Keys match case-insensitively, as they do
// when the payload decodes into ChatQuestionAnswerPayload.
func indicatesSecretAnswer(p ChatMessagePart) bool {
	if p.Kind != ChatPartKindQuestionAnswer || len(p.Payload) == 0 {
		return false
	}
	var fields map[string]json.RawMessage
	// A null payload unmarshals into a nil map without an error.
	if err := json.Unmarshal(p.Payload, &fields); err != nil || fields == nil {
		return true
	}
	for key, value := range fields {
		if !strings.EqualFold(key, "secret") {
			continue
		}
		switch string(value) {
		case "false", "null":
		default:
			return true
		}
	}
	return false
}
