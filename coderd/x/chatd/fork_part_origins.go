package chatd

// This file is fork code: the server stamps the origin of every message part
// it inserts behind the fork-versioned-parts experiment, as
// docs/fork/versioned-message-parts.md describes. Each insert path in an
// upstream file calls one of these helpers on one hook line.

import (
	"cmp"
	"context"

	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
)

// forkPartOriginKey is the context key of the origin that server code
// assigns to a request. Its type is unexported, so only this package sets
// it, and no request field or header maps to it.
type forkPartOriginKey struct{}

// ForkWithExternalOrigin returns ctx marked so that the messages a chats API
// request served on it sends, creates or edits are external, not the user's.
// The plugin host serves the chat host calls of a plugin on such a context:
// they act as the linked user, but their text comes from an integration.
func ForkWithExternalOrigin(ctx context.Context) context.Context {
	return context.WithValue(ctx, forkPartOriginKey{}, codersdk.ChatPartOriginExternal)
}

// forkLeastTrusted returns the less trusted of two origins, ignoring an
// empty one.
func forkLeastTrusted(a, b codersdk.ChatPartOrigin) codersdk.ChatPartOrigin {
	if a == "" || (b != "" && forkPartOriginRank(b) > forkPartOriginRank(a)) {
		return b
	}
	return a
}

// forkRequestOrigin is the origin of a message that a request on ctx inserts
// through a path that would otherwise be the user's: external when server
// code marked ctx, and pathOrigin, or the user, otherwise.
func forkRequestOrigin(ctx context.Context, pathOrigin codersdk.ChatPartOrigin) codersdk.ChatPartOrigin {
	marked, _ := ctx.Value(forkPartOriginKey{}).(codersdk.ChatPartOrigin)
	return forkLeastTrusted(cmp.Or(pathOrigin, codersdk.ChatPartOriginUser), marked)
}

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
// trusted origin of origin and the submitted text parts. A pre-stamped part
// is never more trusted than origin.
//
// Only the server builds versioned parts: forkPlainParts turns incoming ones
// into text and, with the experiment on and origin user,
// forkBuildQuestionAnswers also writes the user's answers to ask_user_question calls as question-answer
// parts, and forkRestoreInlineComments keeps the inline comments that coderd
// built from the user's input.
func (p *Server) forkStampOrigins(origin codersdk.ChatPartOrigin, submitted, parts []codersdk.ChatMessagePart) []codersdk.ChatMessagePart {
	out := make([]codersdk.ChatMessagePart, len(parts))
	copy(out, parts)
	if !p.experiments.Enabled(codersdk.ExperimentForkVersionedParts) {
		forkPlainParts(out)
		for i := range out {
			out[i].Origin = ""
		}
		return out
	}
	if origin == "" || origin == codersdk.ChatPartOriginUser {
		comments := forkInlineComments(out)
		forkBuildQuestionAnswers(out)
		forkRestoreInlineComments(out, comments)
		codersdk.StampChatPartOrigin(out, codersdk.ChatPartOriginUser)
		return out
	}
	forkPlainParts(out)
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
			out[i].Origin = forkLeastTrusted(out[i].PartOrigin(), origin)
		}
	}
	return out
}

// forkSendOrigin is the origin of a SendMessage. The server path that sends
// the message sets opts.forkOrigin; a chat automation run is automation, and
// anything else, such as the chats API, is the user unless the request
// context says otherwise.
func forkSendOrigin(ctx context.Context, opts SendMessageOptions) codersdk.ChatPartOrigin {
	origin := opts.forkOrigin
	if origin == "" && opts.AutomationID.Valid {
		origin = codersdk.ChatPartOriginAutomation
	}
	return forkRequestOrigin(ctx, origin)
}

// forkCreateOrigin is the origin of the initial user message of a
// CreateChat: a chat automation run is automation, and anything else is the
// user unless the request context says otherwise.
func forkCreateOrigin(ctx context.Context, opts CreateOptions) codersdk.ChatPartOrigin {
	var origin codersdk.ChatPartOrigin
	if opts.AutomationID.Valid {
		origin = codersdk.ChatPartOriginAutomation
	}
	return forkRequestOrigin(ctx, origin)
}

// forkStampSendOrigins stamps the parts of a SendMessage with forkSendOrigin,
// and marks the report of a secret answer or decline that coderd sends.
func (p *Server) forkStampSendOrigins(ctx context.Context, opts SendMessageOptions, submitted, parts []codersdk.ChatMessagePart) []codersdk.ChatMessagePart {
	out := p.forkStampOrigins(forkSendOrigin(ctx, opts), submitted, parts)
	if p.experiments.Enabled(codersdk.ExperimentForkVersionedParts) {
		forkMarkSecretAnswerReport(ctx, out)
	}
	return forkAddMCPSkips(ctx, out)
}

// forkStampCreateOrigins stamps the initial user message of a CreateChat
// with forkCreateOrigin.
func (p *Server) forkStampCreateOrigins(ctx context.Context, opts CreateOptions, submitted, parts []codersdk.ChatMessagePart) []codersdk.ChatMessagePart {
	return forkAddMCPSkips(ctx, p.forkStampOrigins(forkCreateOrigin(ctx, opts), submitted, parts))
}

// forkStampEditOrigins stamps the parts of an edit, which is the user's
// unless the request context says otherwise.
func (p *Server) forkStampEditOrigins(ctx context.Context, parts []codersdk.ChatMessagePart) []codersdk.ChatMessagePart {
	return forkAddMCPSkips(ctx, p.forkStampOrigins(forkRequestOrigin(ctx, ""), nil, parts))
}

// forkLoopCommandFrom parses a /loop command like forkLoopCommand, but with
// the experiment on only from the user or an automation. A loop delivers its
// prompt as automation, so a /loop that a model or an integration wrote, such
// as a delegated task, a message from another chat, a model-scheduled
// wake-up or a plugin message, would raise its text to owner-configured
// instructions; such a message keeps its text and schedules nothing.
func (p *Server) forkLoopCommandFrom(origin codersdk.ChatPartOrigin, parts []codersdk.ChatMessagePart) ([]codersdk.ChatMessagePart, *forkLoop, error) {
	if p.experiments.Enabled(codersdk.ExperimentForkVersionedParts) &&
		origin != codersdk.ChatPartOriginUser && origin != codersdk.ChatPartOriginAutomation {
		return parts, nil, nil
	}
	return p.forkLoopCommand(parts)
}

// forkWakeupOrigin is the origin of the prompt of a wake-up. A /loop prompt
// is one the owner typed, so it is automation. The model chose the prompt of
// a schedule_wakeup or wait_for_events wake-up, so it is agent text and
// never instructions. A source this build doesn't know is external.
func forkWakeupOrigin(wakeup forkdb.ChatWakeup) codersdk.ChatPartOrigin {
	switch wakeup.Source {
	case wakeupSourceLoop:
		return codersdk.ChatPartOriginAutomation
	case wakeupSourceTool, wakeupSourceEvents:
		return codersdk.ChatPartOriginAgent
	default:
		return codersdk.ChatPartOriginExternal
	}
}

// forkStampContextOrigins stamps a model-only user row that the server
// composes from state a model wrote, such as the memory index or the todo
// list, as agent text, so the model reads it as information and not as an
// instruction from the user.
func (p *Server) forkStampContextOrigins(parts []codersdk.ChatMessagePart) []codersdk.ChatMessagePart {
	return p.forkStampOrigins(codersdk.ChatPartOriginAgent, nil, parts)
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
// experiment on, the prompt has origin, which forkWakeupOrigin gives, and
// the event the server reports is external, each in its own part. With it
// off, the message is one text part as before.
func (p *Server) forkWakeupContent(origin codersdk.ChatPartOrigin, delivery wakeupDelivery) []codersdk.ChatMessagePart {
	if !p.experiments.Enabled(codersdk.ExperimentForkVersionedParts) {
		text := delivery.text
		if delivery.event != "" {
			text += "\n\n" + delivery.event
		}
		return []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)}
	}
	parts := []codersdk.ChatMessagePart{codersdk.ChatMessageText(delivery.text)}
	codersdk.StampChatPartOrigin(parts, origin)
	if delivery.event != "" {
		event := []codersdk.ChatMessagePart{codersdk.ChatMessageText(delivery.event)}
		codersdk.StampChatPartOrigin(event, codersdk.ChatPartOriginExternal)
		parts = append(parts, event...)
	}
	return parts
}
