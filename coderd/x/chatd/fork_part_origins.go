package chatd

// This file is fork code: the server stamps the origin of every message part
// it inserts behind the fork-versioned-parts experiment, as
// docs/fork/versioned-message-parts.md describes. Each insert path in an
// upstream file calls one of these helpers on one hook line.

import (
	"github.com/coder/coder/v2/codersdk"
)

// forkPartOriginRank orders origins from the most trusted to the least
// trusted. An origin this build doesn't know ranks as external.
func forkPartOriginRank(origin codersdk.ChatPartOrigin) int {
	switch origin {
	case codersdk.ChatPartOriginUser:
		return 0
	case codersdk.ChatPartOriginAutomation, codersdk.ChatPartOriginDelegation:
		return 1
	case codersdk.ChatPartOriginAgent:
		return 2
	default:
		return 3
	}
}

// forkStampOrigins returns parts with the origin of every text part set by
// the server, and never modifies parts or submitted.
//
// With the experiment off, no part records an origin, so the row reads like
// a legacy row. With origin user, or no origin, every text part is the
// user's: nothing a client sends can choose another origin. A server path
// with another origin may stamp its parts before it sends them, such as an
// automation that marks its event data external; such a caller stamps every
// text part. A text part without an origin was then made after the stamping,
// by a prompt-submit hook override or a /loop rewrite, so it gets the least
// trusted origin of origin and the submitted text parts.
func (p *Server) forkStampOrigins(origin codersdk.ChatPartOrigin, submitted, parts []codersdk.ChatMessagePart) []codersdk.ChatMessagePart {
	out := make([]codersdk.ChatMessagePart, len(parts))
	copy(out, parts)
	if !p.experiments.Enabled(codersdk.ExperimentForkVersionedParts) {
		for i := range out {
			out[i].Origin = ""
		}
		return out
	}
	if origin == "" || origin == codersdk.ChatPartOriginUser {
		codersdk.StampChatPartOrigin(out, codersdk.ChatPartOriginUser)
		return out
	}
	fallback := origin
	for _, part := range submitted {
		if part.Type != codersdk.ChatMessagePartTypeText || part.Origin == "" {
			continue
		}
		if o := part.PartOrigin(); forkPartOriginRank(o) > forkPartOriginRank(fallback) {
			fallback = o
		}
	}
	for i := range out {
		if out[i].Type != codersdk.ChatMessagePartTypeText {
			continue
		}
		if out[i].Origin == "" {
			out[i].Origin = fallback
		} else {
			out[i].Origin = out[i].PartOrigin()
		}
	}
	return out
}

// forkStampSendOrigins stamps the parts of a SendMessage. The server path
// that sends the message sets opts.forkOrigin; a chat automation run is
// automation, and anything else, such as the chats API, is the user.
func (p *Server) forkStampSendOrigins(opts SendMessageOptions, submitted, parts []codersdk.ChatMessagePart) []codersdk.ChatMessagePart {
	origin := opts.forkOrigin
	if origin == "" && opts.AutomationID.Valid {
		origin = codersdk.ChatPartOriginAutomation
	}
	return p.forkStampOrigins(origin, submitted, parts)
}

// forkStampCreateOrigins stamps the initial user message of a CreateChat: a
// chat automation run is automation, and anything else is the user.
func (p *Server) forkStampCreateOrigins(opts CreateOptions, submitted, parts []codersdk.ChatMessagePart) []codersdk.ChatMessagePart {
	var origin codersdk.ChatPartOrigin
	if opts.AutomationID.Valid {
		origin = codersdk.ChatPartOriginAutomation
	}
	return p.forkStampOrigins(origin, submitted, parts)
}

// forkStampAutomationContent marks the message of an automation run, which
// automationMessageContent builds: its header and the saved prompt, the
// first two parts, are automation, and the events part it appends after them
// when the run carries events is external. The send or create path clears
// the origins again while the experiment is off.
func forkStampAutomationContent(content []codersdk.ChatMessagePart) []codersdk.ChatMessagePart {
	out := make([]codersdk.ChatMessagePart, len(content))
	copy(out, content)
	split := min(2, len(out))
	codersdk.StampChatPartOrigin(out[:split], codersdk.ChatPartOriginAutomation)
	codersdk.StampChatPartOrigin(out[split:], codersdk.ChatPartOriginExternal)
	return out
}

// forkWakeupContent is the message of a wake-up delivery. With the
// experiment on, the prompt the owner scheduled is automation and the event
// the server reports is external, each in its own part. With it off, the
// message is one text part as before.
func (p *Server) forkWakeupContent(delivery wakeupDelivery) []codersdk.ChatMessagePart {
	if !p.experiments.Enabled(codersdk.ExperimentForkVersionedParts) {
		text := delivery.text
		if delivery.event != "" {
			text += "\n\n" + delivery.event
		}
		return []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)}
	}
	parts := []codersdk.ChatMessagePart{codersdk.ChatMessageText(delivery.text)}
	codersdk.StampChatPartOrigin(parts, codersdk.ChatPartOriginAutomation)
	if delivery.event != "" {
		event := []codersdk.ChatMessagePart{codersdk.ChatMessageText(delivery.event)}
		codersdk.StampChatPartOrigin(event, codersdk.ChatPartOriginExternal)
		parts = append(parts, event...)
	}
	return parts
}
