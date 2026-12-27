package chatd

// This file is fork code: it stores the question that a root chat asks with
// ask_user_question, so that fork_activity can say that the chat waits for an
// answer. commitGenerationStep and StartInterrupt call it.
// descendantQuestionTool stores the question of a descendant.

import (
	"context"
	"encoding/json"

	"charm.land/fantasy"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

// forkRootQuestion returns the row for the last question that content asks,
// the one that the UI offers, or nil when chat gets none.
func (p *Server) forkRootQuestion(chat database.Chat, content []fantasy.Content) *forkdb.UpsertChatDescendantQuestionParams {
	if !p.forkStoresRootQuestion(chat) {
		return nil
	}
	var question *forkdb.UpsertChatDescendantQuestionParams
	for _, block := range content {
		result, ok := asToolResultContent(block)
		if !ok || result.ToolName != askUserQuestionToolName {
			continue
		}
		output, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Result)
		if !ok {
			continue
		}
		if asked := rootQuestionOfResult(chat, result.ToolCallID, []byte(output.Text)); asked != nil {
			question = asked
		}
	}
	return question
}

// forkPartialRootQuestion is forkRootQuestion for the messages that an
// interrupt keeps. They hold the result of a question that was asked beside a
// call that the interrupt stopped.
func (p *Server) forkPartialRootQuestion(chat database.Chat, messages []chatstate.Message) *forkdb.UpsertChatDescendantQuestionParams {
	if !p.forkStoresRootQuestion(chat) {
		return nil
	}
	var question *forkdb.UpsertChatDescendantQuestionParams
	for _, message := range messages {
		var parts []codersdk.ChatMessagePart
		if message.Role != database.ChatMessageRoleTool || json.Unmarshal(message.Content.RawMessage, &parts) != nil {
			continue
		}
		for _, part := range parts {
			if part.ToolName != askUserQuestionToolName || part.IsError {
				continue
			}
			if asked := rootQuestionOfResult(chat, part.ToolCallID, part.Result); asked != nil {
				question = asked
			}
		}
	}
	return question
}

func (p *Server) forkStoresRootQuestion(chat database.Chat) bool {
	return !chat.ParentChatID.Valid && p.experiments.Enabled(codersdk.ExperimentForkChatActivity)
}

// rootQuestionOfResult returns the row for an ask_user_question result, or
// nil when the UI could not read its questions either. Each item of an async
// question has "async": true, which keeps the question pending until an
// answer names its call.
func rootQuestionOfResult(chat database.Chat, callID string, result []byte) *forkdb.UpsertChatDescendantQuestionParams {
	var asked struct {
		Async     bool             `json:"async"`
		Questions []map[string]any `json:"questions"`
	}
	if json.Unmarshal(result, &asked) != nil || len(asked.Questions) == 0 {
		return nil
	}
	if asked.Async {
		for _, item := range asked.Questions {
			item["async"] = true
		}
	}
	questions, err := json.Marshal(asked.Questions)
	if err != nil {
		return nil
	}
	return &forkdb.UpsertChatDescendantQuestionParams{ChatID: chat.ID, ToolCallID: callID, Questions: questions}
}

// forkStoreRootQuestion replaces the question of a chat with question. store
// is the transaction that inserts the result of the question, so the row and
// the result exist together. It does nothing for a nil question.
func forkStoreRootQuestion(ctx context.Context, store database.Store, question *forkdb.UpsertChatDescendantQuestionParams) error {
	if question == nil {
		return nil
	}
	fdb, err := forkdb.From(store)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
	}
	if _, err := fdb.UpsertChatDescendantQuestion(ctx, *question); err != nil {
		return xerrors.Errorf("store the question of a root chat: %w", err)
	}
	return nil
}
