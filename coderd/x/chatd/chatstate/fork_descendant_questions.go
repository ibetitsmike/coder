package chatstate

// This file is fork code: it stores that a descendant question of the
// fork-nested-subagents experiment, or a question of a root chat, is
// answered, in the transaction that inserts the user message that answers or
// retires it. insertMessages calls it. ClearContext and EditMessage retire
// the questions that they take out of the history.

import (
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
)

// QuestionAnswerPrefix starts the user message that answers an
// ask_user_question call. The tool tells the model to expect it, and only a
// message with it answers a secret question.
const QuestionAnswerPrefix = "Answer to ask_user_question call "

// forkRetireDescendantQuestion marks the pending question of the chat
// answered when messages hold a user message that answers or retires it.
func (tx *Tx) forkRetireDescendantQuestion(messages []Message) error {
	arg := forkdb.RetireChatDescendantQuestionParams{ChatID: tx.chatID}
	for _, m := range messages {
		if m.Role != database.ChatMessageRoleUser {
			continue
		}
		if m.Compressed {
			arg.Compressed = true
		}
		if m.Visibility == database.ChatMessageVisibilityModel {
			continue
		}
		arg.Visible = true
		answers := questionAnswers(m)
		arg.Unaddressed = arg.Unaddressed || len(answers) == 0
		arg.Answers = append(arg.Answers, answers...)
	}
	if !arg.Compressed && !arg.Visible {
		return nil
	}
	return tx.forkRetireQuestion(arg)
}

// forkRetireQuestionsSince retires the pending question of the chat when it
// was asked at or after since, because the caller took the history from then
// on out of the chat.
func (tx *Tx) forkRetireQuestionsSince(since time.Time) error {
	return tx.forkRetireQuestion(forkdb.RetireChatDescendantQuestionParams{
		ChatID: tx.chatID, RemovedSince: sql.NullTime{Time: since, Valid: true},
	})
}

func (tx *Tx) forkRetireQuestion(arg forkdb.RetireChatDescendantQuestionParams) error {
	fdb, err := forkdb.From(tx.store)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
	}
	if _, err := fdb.RetireChatDescendantQuestion(tx.ctx, arg); err != nil {
		return xerrors.Errorf("retire descendant question: %w", err)
	}
	return nil
}

// questionAnswers returns, for each text part of m that answers an
// ask_user_question call, the tool call ID, a colon and the body. It reads
// the payload of a question-answer part that decodes, and otherwise the text
// after QuestionAnswerPrefix, as a legacy row or a part at a version this
// build doesn't know holds it. Only a part from the user, or a legacy part
// without an origin, answers a question: text that another chat or an
// integration sent never answers a secret question, though any visible
// message still retires a question that is not secret.
func questionAnswers(m Message) []string {
	if !m.Content.Valid {
		return nil
	}
	var parts []struct {
		Type   string                  `json:"type"`
		Text   string                  `json:"text"`
		Origin codersdk.ChatPartOrigin `json:"origin"`
	}
	// Content that is not an array of parts holds no answer.
	if json.Unmarshal(m.Content.RawMessage, &parts) != nil {
		return nil
	}
	// Content that doesn't decode as codersdk parts answers from its text
	// alone, as it did before the payload existed.
	var versioned []codersdk.ChatMessagePart
	if json.Unmarshal(m.Content.RawMessage, &versioned) != nil || len(versioned) != len(parts) {
		versioned = nil
	}
	var answers []string
	for i, part := range parts {
		if part.Type != string(codersdk.ChatMessagePartTypeText) {
			continue
		}
		if part.Origin != "" && part.Origin != codersdk.ChatPartOriginUser {
			continue
		}
		if versioned != nil {
			if answer, ok := codersdk.DecodeChatQuestionAnswer(versioned[i]); ok {
				text := answer.ToolCallID + ":"
				if answer.Body != "" {
					text += "\n" + answer.Body
				}
				answers = append(answers, text)
				continue
			}
		}
		if rest, ok := strings.CutPrefix(part.Text, QuestionAnswerPrefix); ok {
			answers = append(answers, rest)
		}
	}
	return answers
}
