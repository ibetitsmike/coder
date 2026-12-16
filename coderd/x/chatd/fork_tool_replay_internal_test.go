package chatd

// This file is fork code: it replays whole tool batches through the chat loop
// with the tool call IDs that generation.go derives, to check that a replay
// is scoped to the chat, the step and the call.

import (
	"context"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// forkRunToolStep runs calls as one step of chat, whose assistant message
// has ID messageID, the way generation.go does, and returns the results in
// call order. Running it again with the same arguments is the replay that
// follows a disconnect after the tools ran and before their results were
// saved.
func forkRunToolStep(ctx context.Context, t *testing.T, tools []fantasy.AgentTool, chatID uuid.UUID, messageID int64, calls []fantasy.ToolCallContent) []fantasy.ToolResultContent {
	t.Helper()
	results := forkExecuteToolStep(ctx, t, tools, chatID, messageID, calls)
	for _, tr := range results {
		_, failed := tr.Result.(fantasy.ToolResultOutputContentError)
		require.False(t, failed, "%s failed: %v", tr.ToolName, tr.Result)
	}
	return results
}

// forkExecuteToolStep is forkRunToolStep for steps whose calls may fail.
func forkExecuteToolStep(ctx context.Context, t *testing.T, tools []fantasy.AgentTool, chatID uuid.UUID, messageID int64, calls []fantasy.ToolCallContent) []fantasy.ToolResultContent {
	t.Helper()
	ids := chattool.ToolCallIDs(chatID, messageID, calls)
	step, err := chatloop.ExecuteLocalTools(ctx, chatloop.ExecuteLocalToolsOptions{
		Tools:     tools,
		ToolCalls: calls,
		ToolCallContext: func(ctx context.Context, tc fantasy.ToolCallContent) context.Context {
			if id, ok := ids[tc.ToolCallID]; ok {
				return workspacesdk.WithToolCallID(ctx, id)
			}
			return ctx
		},
		Logger: testutil.Logger(t),
		Clock:  quartz.NewReal(),
	})
	require.NoError(t, err)
	var results []fantasy.ToolResultContent
	for _, c := range step.Content {
		if tr, ok := fantasy.AsContentType[fantasy.ToolResultContent](c); ok {
			results = append(results, tr)
		}
	}
	require.Len(t, results, len(calls))
	return results
}

// TestForkToolBatchReplay replays message_agent and spawn_agent batches. A
// replay of a step delivers nothing again and returns the first results.
// Calls with identical arguments are distinct calls, and a provider call ID
// that comes back in a later step is a new call.
func TestForkToolBatchReplay(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (nestedSubagentsFixture, []fantasy.AgentTool) {
		t.Helper()
		f := newNestedSubagentsFixture(t, codersdk.Experiments{
			codersdk.ExperimentForkNestedSubagents,
			codersdk.ExperimentForkToolOrdering,
		}, Limits{})
		ctx := chatdTestContext(t)
		tools, err := f.server.subagentTools(ctx, func() database.Chat { return f.root }, f.root.LastModelConfigID)
		require.NoError(t, err)
		tools, err = f.server.appendForkTools(ctx, tools, f.root, f.root.LastModelConfigID)
		require.NoError(t, err)
		return f, tools
	}

	t.Run("MessageAgent", func(t *testing.T) {
		t.Parallel()
		f, tools := setup(t)
		ctx := chatdTestContext(t)
		child, err := f.spawn(t, f.root, childSubagentChatOptions{})
		require.NoError(t, err)
		delivered := func() int {
			t.Helper()
			count := 0
			msgs, err := f.db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{ChatID: child.ID})
			require.NoError(t, err)
			for _, msg := range msgs {
				if msg.Content.Valid {
					count += strings.Count(string(msg.Content.RawMessage), "SAME-NOTE")
				}
			}
			queued, err := f.db.GetChatQueuedMessages(ctx, child.ID)
			require.NoError(t, err)
			for _, msg := range queued {
				count += strings.Count(string(msg.Content), "SAME-NOTE")
			}
			return count
		}
		call := func(id string) fantasy.ToolCallContent {
			return fantasy.ToolCallContent{
				ToolCallID: id,
				ToolName:   messageAgentToolName,
				Input:      `{"chat_id":"` + child.ID.String() + `","message":"SAME-NOTE"}`,
			}
		}

		step := []fantasy.ToolCallContent{call("call_a"), call("call_b")}
		first := forkRunToolStep(ctx, t, tools, f.root.ID, 100, step)
		require.Equal(t, 2, delivered(), "identical arguments in two calls send twice")

		replay := forkRunToolStep(ctx, t, tools, f.root.ID, 100, step)
		require.Equal(t, 2, delivered(), "a replay of the step sends nothing")
		require.Equal(t, first, replay, "a replay returns the first results")

		forkRunToolStep(ctx, t, tools, f.root.ID, 101, []fantasy.ToolCallContent{call("call_a")})
		require.Equal(t, 3, delivered(), "a provider call ID reused in a later step is a new call")

		// Calls that share a provider ID in one step get no tool call ID,
		// so neither can return the other's result.
		forkRunToolStep(ctx, t, tools, f.root.ID, 102, []fantasy.ToolCallContent{call("call_c"), call("call_c")})
		require.Equal(t, 5, delivered(), "calls that share a provider ID both send")
	})

	t.Run("SpawnAgent", func(t *testing.T) {
		t.Parallel()
		f, tools := setup(t)
		ctx := chatdTestContext(t)
		children := func() int {
			t.Helper()
			rows, err := f.db.GetChildChatsByParentIDs(ctx, database.GetChildChatsByParentIDsParams{ParentIds: []uuid.UUID{f.root.ID}})
			require.NoError(t, err)
			return len(rows)
		}
		call := func(id string) fantasy.ToolCallContent {
			return fantasy.ToolCallContent{
				ToolCallID: id,
				ToolName:   spawnAgentToolName,
				Input:      `{"type":"general","prompt":"do the work"}`,
			}
		}

		step := []fantasy.ToolCallContent{call("call_a"), call("call_b")}
		first := forkRunToolStep(ctx, t, tools, f.root.ID, 200, step)
		require.Equal(t, 2, children(), "identical arguments in two calls spawn two children")
		require.NotEqual(t, first[0].Result, first[1].Result)

		replay := forkRunToolStep(ctx, t, tools, f.root.ID, 200, step)
		require.Equal(t, 2, children(), "a replay of the step spawns nothing")
		require.Equal(t, first, replay, "a replay returns the first children")

		forkRunToolStep(ctx, t, tools, f.root.ID, 201, []fantasy.ToolCallContent{call("call_a")})
		require.Equal(t, 3, children(), "a provider call ID reused in a later step is a new call")
	})
}
