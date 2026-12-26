package chatd

// This file is fork code: it drives one real `coder tool spawn_agent` bash
// call through the dispatcher and reads the child chat row, so the bash
// path inherits the parent turn's model and effort exactly as a native
// spawn does.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/codersdk"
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
	}{
		{
			name:       "On",
			rootEffort: "high",
			wantEffort: "high",
			wantValid:  true,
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

			child := o.spawn(ctx, t, "call_spawn")

			require.Equal(t, o.root.LastModelConfigID, child.LastModelConfigID)
			if !tc.wantValid {
				require.False(t, child.LastReasoningEffort.Valid)
				return
			}
			require.True(t, child.LastReasoningEffort.Valid)
			require.Equal(t, database.ChatReasoningEffort(tc.wantEffort), child.LastReasoningEffort.ChatReasoningEffort)
		})
	}
}
