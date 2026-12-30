package db2sdk

import "github.com/coder/coder/v2/codersdk"

// forkClientPart prepares a part of a message for an API response, as
// docs/fork/versioned-message-parts.md describes. It reports false when the
// audience of the part excludes the user, and otherwise redacts a protected
// question answer before any reader falls back to its text. A bash call also
// gets its description as model_intent.
func forkClientPart(p *codersdk.ChatMessagePart) bool {
	if !p.VisibleToUser() {
		return false
	}
	*p = codersdk.RedactProtectedChatPart(*p)
	p.Args = forkBashIntentArgs(*p)
	return true
}
