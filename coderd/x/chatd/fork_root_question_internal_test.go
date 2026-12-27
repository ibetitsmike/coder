package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	coderdpubsub "github.com/coder/coder/v2/coderd/pubsub"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

const forkRootAsk = `{"questions":[{"header":"h","question":"q?","options":[{"label":"a"},{"label":"b"}]}]}`

// TestForkRootQuestion asks a question in a root chat with the tool and
// through bash. The stored call ID is the one that the answer has to name.
func TestForkRootQuestion(t *testing.T) {
	t.Parallel()
	enabled := codersdk.Experiments{codersdk.ExperimentForkChatActivity}
	for _, tc := range []struct {
		name        string
		bash, plan  bool
		experiments codersdk.Experiments
		stored      bool
	}{
		{name: "Tool", experiments: enabled, stored: true},
		{name: "Bash", bash: true, experiments: enabled, stored: true},
		{name: "PlanModeTool", plan: true, experiments: enabled, stored: true},
		{name: "PlanModeBash", bash: true, plan: true, experiments: enabled, stored: true},
		{name: "WithoutExperiment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			events := make(chan codersdk.ChatWatchForkChange, 16)
			opts := forkCLIParkOptions{
				noSource: !tc.bash, planMode: tc.plan, experiments: tc.experiments,
				clientType: database.ChatClientTypeUi,
				steps:      [][]chattest.AnthropicChunk{chattest.AnthropicToolCallChunks(askUserQuestionToolName, forkRootAsk)},
				setup: func(server *Server, _ database.Store, user database.User, _ database.Organization) {
					cancel, err := server.pubsub.Subscribe(coderdpubsub.ChatWatchEventChannel(user.ID), func(_ context.Context, payload []byte) {
						var event codersdk.ChatWatchEvent
						if json.Unmarshal(payload, &event) == nil && event.ForkChange != nil {
							events <- *event.ForkChange
						}
					})
					require.NoError(t, err)
					t.Cleanup(cancel)
				},
			}
			if tc.bash {
				opts.control = forkCLIControlScope()
				opts.steps = [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIPauseAsk)}
			}
			f := newForkCLIParkFixture(t, opts)
			f.wait(t, database.ChatStatusWaiting)

			question, err := f.store.fdb.GetPendingChatDescendantQuestion(f.ctx, f.chat.ID)
			if !tc.stored {
				require.ErrorIs(t, err, sql.ErrNoRows)
				return
			}
			require.NoError(t, err)
			require.Equal(t, codersdk.ChatWatchForkChange{
				ChatID: f.chat.ID, RootChatID: f.chat.ID, Facets: []codersdk.ChatWatchForkFacet{codersdk.ChatWatchForkFacetQuestions},
			}, testutil.RequireReceive(f.ctx, t, events))

			result := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)[0]
			callID, items := result.ToolCallID, `[{"header":"h","question":"q?","options":[{"label":"a"},{"label":"b"}],"async":false}]`
			if tc.bash {
				callID = f.controlRows(t)[0].RequestID.String()
			}
			if !tc.plan {
				items = `[{"header":"h","question":"q?","options":[{"label":"a"},{"label":"b"}],"async":true}]`
				require.Contains(t, string(result.Result), chatstate.QuestionAnswerPrefix+callID+":")
			}
			require.Equal(t, callID, question.ToolCallID)
			require.JSONEq(t, items, string(question.Questions))

			// descendantQuestionTool stores the question of a child itself. A
			// second write could reopen a question that is answered.
			asked := []fantasy.Content{fantasy.ToolResultContent{
				ToolName: askUserQuestionToolName, Result: fantasy.ToolResultOutputContentText{Text: forkRootAsk},
			}}
			require.NotNil(t, f.server.forkRootQuestion(f.chat, asked))
			// The UI offers the last question of a step.
			last := f.server.forkRootQuestion(f.chat, append(asked, fantasy.ToolResultContent{
				ToolCallID: "last", ToolName: askUserQuestionToolName, Result: fantasy.ToolResultOutputContentText{Text: forkRootAsk},
			}))
			require.Equal(t, "last", last.ToolCallID)
			child := f.chat
			child.ParentChatID = uuid.NullUUID{UUID: f.chat.ID, Valid: true}
			require.Nil(t, f.server.forkRootQuestion(child, asked))
		})
	}
}

// TestForkRootQuestionFailedCommit fails the commit of the step after it wrote
// the question.
func TestForkRootQuestionFailedCommit(t *testing.T) {
	t.Parallel()
	ready := make(chan struct{})
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		noSource: true, clientType: database.ChatClientTypeUi,
		experiments: codersdk.Experiments{codersdk.ExperimentForkChatActivity},
		steps:       [][]chattest.AnthropicChunk{chattest.AnthropicToolCallChunks(askUserQuestionToolName, forkRootAsk)},
		onStream:    func(int) { <-ready },
	})
	_, err := f.store.sqlDB.ExecContext(f.ctx, `
		CREATE FUNCTION fail_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no commit'; END $$;
		CREATE CONSTRAINT TRIGGER fail_commit AFTER INSERT ON chat_messages DEFERRABLE INITIALLY DEFERRED
			FOR EACH ROW WHEN (NEW.role = 'tool') EXECUTE FUNCTION fail_commit();`)
	close(ready)
	require.NoError(t, err)
	f.wait(t, database.ChatStatusError)
	_, err = f.store.fdb.GetPendingChatDescendantQuestion(f.ctx, f.chat.ID)
	require.ErrorIs(t, err, sql.ErrNoRows)
}
