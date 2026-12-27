package chatd

// This file is fork code: it stores the question that a root chat asks with
// ask_user_question, so that fork_activity can say that the chat waits for an
// answer. commitGenerationStep calls it. descendantQuestionTool stores the
// question of a descendant.

import (
	"context"
	"encoding/json"

	"charm.land/fantasy"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
)

// forkRootQuestion returns the row for the last question that content asks,
// the one that the UI offers. It returns nil when content asks none, for a
// descendant, and without the fork-chat-activity experiment. Each item gets
// "async". True keeps the question pending until an answer names its call, and
// false until a message that does not answer another call.
func (p *Server) forkRootQuestion(chat database.Chat, content []fantasy.Content) *forkdb.UpsertChatDescendantQuestionParams {
	if chat.ParentChatID.Valid || !p.experiments.Enabled(codersdk.ExperimentForkChatActivity) {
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
		var asked struct {
			Async     bool             `json:"async"`
			Questions []map[string]any `json:"questions"`
		}
		// The UI offers no result that it cannot read either.
		if json.Unmarshal([]byte(output.Text), &asked) != nil || len(asked.Questions) == 0 {
			continue
		}
		for _, item := range asked.Questions {
			item["async"] = asked.Async
		}
		questions, err := json.Marshal(asked.Questions)
		if err != nil {
			continue
		}
		question = &forkdb.UpsertChatDescendantQuestionParams{ChatID: chat.ID, ToolCallID: result.ToolCallID, Questions: questions}
	}
	return question
}

// forkStoreRootQuestion replaces the question of a chat with question. store
// is the transaction that inserts the result of the question, so a step that
// fails to commit stores no question. It does nothing for a nil question.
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
