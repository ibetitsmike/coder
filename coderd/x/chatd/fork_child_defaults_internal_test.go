package chatd

// This file is fork code: it drives one real `coder tool spawn_agent` bash
// call through the dispatcher and reads the child chat row and the result,
// so the bash path inherits and reports the parent turn's model and effort
// exactly as a native spawn does.

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// forkChildDefaultsSetRootEffort stamps the effort of the root's latest
// message and of the root chat, so the turn carries an effort other than
// the model default.
func forkChildDefaultsSetRootEffort(ctx context.Context, t *testing.T, f nestedSubagentsFixture, msgID int64, effort string) {
	t.Helper()
	_, err := f.sqlDB.ExecContext(ctx,
		"UPDATE chat_messages SET reasoning_effort = $1 WHERE id = $2",
		effort, msgID)
	require.NoError(t, err)
	_, err = f.sqlDB.ExecContext(ctx,
		"UPDATE chats SET last_reasoning_effort = $1 WHERE id = $2",
		effort, f.root.ID)
	require.NoError(t, err)
	root, err := f.db.GetChatByID(ctx, f.root.ID)
	require.NoError(t, err)
	f.root = root
	require.True(t, f.root.LastReasoningEffort.Valid)
	require.Equal(t, database.ChatReasoningEffort(effort), f.root.LastReasoningEffort.ChatReasoningEffort)
}

// TestForkChildDefaultsBashSpawn runs `coder tool spawn_agent` through the
// dispatcher: the child chat keeps the parent turn's model and effort. With
// the experiment off the child gets no effort, so it falls to the model
// default.
func TestForkChildDefaultsBashSpawn(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		experiments codersdk.Experiments
		rootEffort  string
		wantEffort  string
		wantValid   bool
		// legacyReasoningOff turns reasoning off with the deprecated
		// openai_config setting, so the model call sends no effort.
		legacyReasoningOff bool
	}{
		{
			name:       "On",
			rootEffort: "high",
			wantEffort: "high",
			wantValid:  true,
		},
		{
			name:               "LegacyReasoningOff",
			rootEffort:         "high",
			wantEffort:         "high",
			wantValid:          true,
			legacyReasoningOff: true,
		},
		{
			name:        "Off",
			experiments: codersdk.Experiments{codersdk.ExperimentForkNestedSubagents},
			rootEffort:  "high",
			wantValid:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if len(tc.experiments) == 0 {
				tc.experiments = codersdk.Experiments{
					codersdk.ExperimentForkNestedSubagents,
					codersdk.ExperimentForkChildDefaults,
				}
			}
			f := newNestedSubagentsFixture(t, tc.experiments, Limits{})
			ctx := chatdTestContext(t)

			// Stamp the effort on the root chat and on the message the
			// journal fixture names, so the turn carries it.
			jf := newForkCLIRerunJournal(ctx, t, f.db, f.root)
			forkChildDefaultsSetRootEffort(ctx, t, f, jf.msg.ID, tc.rootEffort)
			_, err := f.sqlDB.ExecContext(ctx,
				`UPDATE chat_model_configs SET options = jsonb_build_object(
					'reasoning_effort', '{"default":"low","max":"high"}'::jsonb,
					'openai_config', jsonb_build_object('reasoning_model', NOT $2::boolean)) WHERE id = $1`,
				f.root.LastModelConfigID, tc.legacyReasoningOff)
			require.NoError(t, err)

			// The turn parent snapshot carries the turn's effort, so it is
			// taken after the stamp.
			turnSnapshot, err := f.db.GetChatByID(ctx, f.root.ID)
			require.NoError(t, err)
			tools, err := f.server.subagentTools(ctx, func() database.Chat { return turnSnapshot }, turnSnapshot.LastModelConfigID)
			require.NoError(t, err)
			tools, err = f.server.appendForkTools(ctx, tools, turnSnapshot, turnSnapshot.LastModelConfigID)
			require.NoError(t, err)
			o := newForkCLIOrchestrationOnWithJournal(ctx, t, f, tools, jf)
			o.root = turnSnapshot

			result := forkCLIResultJSON(t, o.call(ctx, t, "call_spawn", forkCLISpawnCommand))
			child, err := f.db.GetChatByID(ctx, uuid.MustParse(result["chat_id"].(string)))
			require.NoError(t, err)

			// A crash can lose the journaled result. The call then runs
			// again under its ID, finds the child and gives the same result.
			spawn := tools[slices.IndexFunc(tools, func(tool fantasy.AgentTool) bool { return tool.Info().Name == spawnAgentToolName })]
			replay, err := spawn.Run(
				workspacesdk.WithToolCallID(ctx, chattool.ToolCallID(o.root.ID, jf.msg.ID, "call_spawn")),
				fantasy.ToolCall{ID: "call_spawn", Name: spawnAgentToolName, Input: `{"type":"general","prompt":"do the work"}`})
			require.NoError(t, err)
			var replayed map[string]any
			require.NoError(t, json.Unmarshal([]byte(replay.Content), &replayed), replay.Content)
			require.Equal(t, result, replayed)

			require.Equal(t, o.root.LastModelConfigID, child.LastModelConfigID)
			if !tc.wantValid {
				require.False(t, child.LastReasoningEffort.Valid)
				require.NotContains(t, result, "model")
				require.NotContains(t, result, "reasoning_effort")
				return
			}
			require.True(t, child.LastReasoningEffort.Valid)
			require.Equal(t, database.ChatReasoningEffort(tc.wantEffort), child.LastReasoningEffort.ChatReasoningEffort)
			require.Equal(t, "Test Model", result["model"])
			if tc.legacyReasoningOff {
				require.NotContains(t, result, "reasoning_effort")
				return
			}
			require.Equal(t, tc.wantEffort, result["reasoning_effort"])
		})
	}
}
