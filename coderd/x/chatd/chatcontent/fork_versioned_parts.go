package chatcontent

import (
	"encoding/json"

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
