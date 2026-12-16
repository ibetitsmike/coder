package chatprompt

import (
	"encoding/json"
	"regexp"

	"github.com/coder/coder/v2/codersdk"
)

// forkPartNulFields classifies the versioned part fields of
// codersdk.ChatMessagePart that docs/fork/versioned-message-parts.md
// describes. The payload holds user text, so it is encoded like Args. The
// other fields are enums.
var forkPartNulFields = []partNulField{
	{name: "Payload", policy: nulEncode, raw: func(p *codersdk.ChatMessagePart) *json.RawMessage { return &p.Payload }},
	{name: "Kind", policy: nulReject, str: func(p *codersdk.ChatMessagePart) *string { return (*string)(&p.Kind) }},
	{name: "Origin", policy: nulReject, str: func(p *codersdk.ChatMessagePart) *string { return (*string)(&p.Origin) }},
	{name: "Audience", policy: nulReject, str: func(p *codersdk.ChatMessagePart) *string { return (*string)(&p.Audience) }},
}

// Package variables initialize before init functions, so partNulFields is
// already populated here.
func init() {
	partNulFields = append(partNulFields, forkPartNulFields...)
}

// chatPartTreatment is how the model should treat the content of a part.
type chatPartTreatment string

const (
	chatPartTreatmentInstructions chatPartTreatment = "instructions"
	chatPartTreatmentInformation  chatPartTreatment = "information"
)

// chatPartTreatmentFor is the instruction policy of an origin. It is kept
// apart from the origin, which only records where content came from.
// External content, and any origin this build doesn't know, is information
// and never instructions.
func chatPartTreatmentFor(origin codersdk.ChatPartOrigin) chatPartTreatment {
	switch origin {
	case codersdk.ChatPartOriginAutomation, codersdk.ChatPartOriginAgent:
		return chatPartTreatmentInstructions
	default:
		return chatPartTreatmentInformation
	}
}

// chatPartMarkerLookalike matches text that could open or close a
// provenance marker.
var chatPartMarkerLookalike = regexp.MustCompile(`(?i)<\s*(/?)\s*message-part`)

// forkModelParts returns the parts of a message as a model prompt may hold
// them, as docs/fork/versioned-message-parts.md describes. It drops parts
// whose audience excludes the model, redacts protected question answers
// before the prompt falls back to their text, and wraps text whose origin
// isn't the user in a provenance marker. It doesn't modify parts.
func forkModelParts(parts []codersdk.ChatMessagePart) []codersdk.ChatMessagePart {
	out := make([]codersdk.ChatMessagePart, 0, len(parts))
	for _, part := range parts {
		if !part.VisibleToModel() {
			continue
		}
		part = codersdk.RedactProtectedChatPart(part)
		origin := part.PartOrigin()
		if part.Type == codersdk.ChatMessagePartTypeText && origin != "" && origin != codersdk.ChatPartOriginUser {
			text := chatPartMarkerLookalike.ReplaceAllString(part.Text, "&lt;${1}message-part")
			part.Text = `<message-part origin="` + string(origin) + `" treatment="` + string(chatPartTreatmentFor(origin)) + `">` + "\n" + text + "\n</message-part>"
		}
		out = append(out, part)
	}
	return out
}
