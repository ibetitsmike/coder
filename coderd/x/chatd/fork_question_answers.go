package chatd

// This file is fork code: the server writes the answers to ask_user_question
// calls as question-answer parts behind the fork-versioned-parts experiment,
// as docs/fork/versioned-message-parts.md describes. The stamping helpers in
// fork_part_origins.go call it.

import (
	"context"
	"strings"

	"github.com/coder/coder/v2/codersdk"
)

// forkPlainParts rewrites parts in place so that only the server builds
// versioned parts. It turns every incoming versioned part into plain text,
// after it redacts a protected answer, because no caller of an insert path
// sends one. The parts of every origin but user stay text this way, so a
// message from a model or an integration never becomes the user's answer.
func forkPlainParts(parts []codersdk.ChatMessagePart) {
	for i := range parts {
		if parts[i].Type != codersdk.ChatMessagePartTypeText {
			continue
		}
		if parts[i].Kind != "" || len(parts[i].Payload) > 0 || parts[i].KindVersion != 0 {
			parts[i] = codersdk.RedactProtectedChatPart(parts[i])
			parts[i].Kind, parts[i].KindVersion, parts[i].Payload = "", 0, nil
		}
	}
}

// forkBuildQuestionAnswers rewrites the parts of a user message in place. It
// calls forkPlainParts, then turns each text part that is exactly an answer,
// a first line "Answer to ask_user_question call <id>:" and an optional body
// after it, into a question-answer part with the same text.
func forkBuildQuestionAnswers(parts []codersdk.ChatMessagePart) {
	forkPlainParts(parts)
	for i := range parts {
		if parts[i].Type != codersdk.ChatMessagePartTypeText {
			continue
		}
		payload, ok := forkParseQuestionAnswer(parts[i].Text)
		if !ok {
			continue
		}
		forkSetQuestionAnswer(&parts[i], payload)
	}
}

// forkParseQuestionAnswer parses the text of an answer the way the web UI
// writes it. It never sets Secret or Declined: only the server's own report
// of a secret answer sets them.
func forkParseQuestionAnswer(text string) (codersdk.ChatQuestionAnswerPayload, bool) {
	rest, ok := strings.CutPrefix(text, codersdk.ChatQuestionAnswerPrefix)
	if !ok {
		return codersdk.ChatQuestionAnswerPayload{}, false
	}
	line, body, _ := strings.Cut(rest, "\n")
	id, ok := strings.CutSuffix(line, ":")
	if !ok || id == "" {
		return codersdk.ChatQuestionAnswerPayload{}, false
	}
	return codersdk.ChatQuestionAnswerPayload{ToolCallID: id, Body: body}, true
}

// forkSetQuestionAnswer makes part the question-answer part of payload when
// the part's fallback would stay exactly the text it has, so the transcript
// and the model read the same text as before. It keeps the part's other
// fields, such as its audience.
func forkSetQuestionAnswer(part *codersdk.ChatMessagePart, payload codersdk.ChatQuestionAnswerPayload) {
	built, err := codersdk.NewChatQuestionAnswerPart(payload)
	if err != nil || built.Text != part.Text {
		return
	}
	part.Kind, part.KindVersion, part.Payload = built.Kind, built.KindVersion, built.Payload
}

// forkMarkSecretAnswerReport marks the answer part of the message that
// reports a secret answer, or the user's decline of a secret question, which
// coderd sends on a context that WithSecretAnswerReport or
// WithSecretAnswerDecline marked. The part must already be the user's answer
// and hold exactly the server's report for that question, so no other text
// becomes a secret or declined answer.
func forkMarkSecretAnswerReport(ctx context.Context, parts []codersdk.ChatMessagePart) {
	report, ok := ctx.Value(secretAnswerReportKey{}).(secretAnswerReport)
	if !ok {
		return
	}
	for i := range parts {
		if parts[i].PartOrigin() != codersdk.ChatPartOriginUser {
			continue
		}
		if _, ok := codersdk.DecodeChatQuestionAnswer(parts[i]); !ok {
			continue
		}
		payload := codersdk.ChatQuestionAnswerPayload{ToolCallID: report.toolCallID, Secret: true}
		if report.declined {
			payload = codersdk.ChatQuestionAnswerPayload{
				ToolCallID: report.toolCallID,
				Body:       codersdk.ChatSecretAnswerDeclineReport(),
				Declined:   true,
			}
		}
		forkSetQuestionAnswer(&parts[i], payload)
	}
}
