package chatd

// This file is fork code: it tests that message_agent and wait_agent calls for
// one child in one step run in call order (fork_tool_ordering.go).

import (
	"context"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	coderdpubsub "github.com/coder/coder/v2/coderd/pubsub"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// forkGatedTool runs before ahead of the tool it wraps and after behind it.
// It forwards the order key, as the production wrappers do.
type forkGatedTool struct {
	fantasy.AgentTool
	before func(ctx context.Context)
	after  func(ctx context.Context, resp fantasy.ToolResponse)
}

func (g forkGatedTool) ToolCallOrderKey(input string) string {
	ordered, ok := g.AgentTool.(interface{ ToolCallOrderKey(string) string })
	if !ok {
		return ""
	}
	return ordered.ToolCallOrderKey(input)
}

func (g forkGatedTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	if g.before != nil {
		g.before(ctx)
	}
	resp, err := g.AgentTool.Run(ctx, call)
	if g.after != nil {
		g.after(ctx, resp)
	}
	return resp, err
}

// TestForkMessageThenWaitSameStep runs message_agent and then wait_agent for
// one child in one step. The child already has a report from an earlier turn.
// wait_agent must return the reply to the new message, and must not report
// the old reply as success when the message was not delivered.
func TestForkMessageThenWaitSameStep(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, message string) (msgResult, waitResult fantasy.ToolResultContent) {
		t.Helper()
		f := newNestedSubagentsFixture(t, codersdk.Experiments{
			codersdk.ExperimentForkNestedSubagents,
			codersdk.ExperimentForkToolOrdering,
		}, Limits{})
		ctx := chatdTestContext(t)
		child, err := f.spawn(t, f.root, childSubagentChatOptions{})
		require.NoError(t, err)
		insertAssistantMessage(t, f.db, child.ID, f.root.LastModelConfigID, "OLD-REPORT")
		setChatStatus(ctx, t, f.db, child.ID, database.ChatStatusWaiting, "")

		tools, err := f.server.subagentTools(ctx, func() database.Chat { return f.root }, f.root.LastModelConfigID)
		require.NoError(t, err)
		tools, err = f.server.appendForkTools(ctx, tools, f.root, f.root.LastModelConfigID)
		require.NoError(t, err)

		// The message waits for wait_agent to return, or for a bound, so a
		// batch that runs both calls at once lets wait_agent read the child
		// before the message reaches it.
		waitDone := make(chan struct{})
		for i, tool := range tools {
			switch tool.Info().Name {
			case messageAgentToolName:
				tools[i] = forkGatedTool{AgentTool: tool, before: func(context.Context) {
					select {
					case <-waitDone:
					case <-time.After(testutil.IntervalSlow):
					}
				}, after: func(ctx context.Context, resp fantasy.ToolResponse) {
					if resp.IsError {
						return
					}
					// The child answers the new message.
					delivered, err := f.db.GetChatByID(ctx, child.ID)
					assert.NoError(t, err)
					assert.NotEqual(t, database.ChatStatusWaiting, delivered.Status,
						"a delivered message leaves the child busy until it replies")
					insertAssistantMessage(t, f.db, child.ID, f.root.LastModelConfigID, "NEW-REPORT")
					setChatStatus(ctx, t, f.db, child.ID, database.ChatStatusWaiting, "")
					_ = f.server.pubsub.Publish(coderdpubsub.ChatStateUpdateChannel(child.ID), []byte("{}"))
				}}
			case "wait_agent":
				tools[i] = forkGatedTool{AgentTool: tool, after: func(context.Context, fantasy.ToolResponse) {
					close(waitDone)
				}}
			}
		}

		calls := []fantasy.ToolCallContent{
			{ToolCallID: "msg", ToolName: messageAgentToolName, Input: `{"chat_id":"` + child.ID.String() + `","message":"` + message + `"}`},
			{ToolCallID: "wait", ToolName: "wait_agent", Input: `{"chat_id":"` + child.ID.String() + `","timeout_seconds":30}`},
		}
		step, err := chatloop.ExecuteLocalTools(ctx, chatloop.ExecuteLocalToolsOptions{
			Tools:     tools,
			ToolCalls: calls,
			Logger:    testutil.Logger(t),
			Clock:     quartz.NewReal(),
		})
		require.NoError(t, err)
		results := map[string]fantasy.ToolResultContent{}
		for _, c := range step.Content {
			if tr, ok := fantasy.AsContentType[fantasy.ToolResultContent](c); ok {
				results[tr.ToolCallID] = tr
			}
		}
		require.Len(t, results, 2)
		return results["msg"], results["wait"]
	}
	resultText := func(t *testing.T, tr fantasy.ToolResultContent) (string, bool) {
		t.Helper()
		switch r := tr.Result.(type) {
		case fantasy.ToolResultOutputContentText:
			return r.Text, false
		case fantasy.ToolResultOutputContentError:
			return r.Error.Error(), true
		}
		t.Fatalf("unexpected result %T", tr.Result)
		return "", false
	}

	t.Run("Delivered", func(t *testing.T) {
		t.Parallel()
		msg, wait := run(t, "do more")
		_, msgErr := resultText(t, msg)
		require.False(t, msgErr)
		text, waitErr := resultText(t, wait)
		require.False(t, waitErr, text)
		require.Contains(t, text, "NEW-REPORT")
		require.NotContains(t, text, "OLD-REPORT")
	})

	t.Run("DeliveryFailed", func(t *testing.T) {
		t.Parallel()
		msg, wait := run(t, " ")
		_, msgErr := resultText(t, msg)
		require.True(t, msgErr)
		text, waitErr := resultText(t, wait)
		require.True(t, waitErr, "a wait after a failed message must not succeed: %s", text)
		require.NotContains(t, text, "OLD-REPORT")
	})
}

// TestForkToolDeclarations checks that every built-in tool a chat gets
// with every fork experiment on has a declaration, and that the declared
// ordering is the one the chat loop applies.
func TestForkToolDeclarations(t *testing.T) {
	t.Parallel()

	for _, decl := range forkToolDeclarations {
		require.NotEmpty(t, decl.replay)
		require.Equal(t, decl.ordering == forkOrderKeyed, decl.orderKey != nil)
	}

	tools := func(t *testing.T, experiments codersdk.Experiments) []fantasy.AgentTool {
		t.Helper()
		f := newNestedSubagentsFixture(t, experiments, Limits{})
		ctx := chatdTestContext(t)
		tools, err := f.server.subagentTools(ctx, func() database.Chat { return f.root }, f.root.LastModelConfigID)
		require.NoError(t, err)
		tools, err = f.server.appendForkTools(ctx, tools, f.root, f.root.LastModelConfigID)
		require.NoError(t, err)
		return tools
	}
	input := `{"chat_id":"` + uuid.NewString() + `"}`

	t.Run("Enabled", func(t *testing.T) {
		t.Parallel()
		for _, tool := range tools(t, codersdk.ForkExperiments) {
			name := tool.Info().Name
			decl, ok := forkToolDeclarations[name]
			require.True(t, ok, "tool %q has no declaration", name)
			serial, _ := tool.(interface{ SerialToolCalls() bool })
			require.Equal(t, decl.ordering == forkOrderSerial, serial != nil && serial.SerialToolCalls(), name)
			ordered, _ := tool.(interface{ ToolCallOrderKey(string) string })
			require.Equal(t, decl.ordering == forkOrderKeyed, ordered != nil && ordered.ToolCallOrderKey(input) != "", name)
		}
	})

	t.Run("Disabled", func(t *testing.T) {
		t.Parallel()
		for _, tool := range tools(t, codersdk.Experiments{codersdk.ExperimentForkNestedSubagents}) {
			_, ordered := tool.(interface{ ToolCallOrderKey(string) string })
			require.False(t, ordered, "tool %q is ordered without fork-tool-ordering", tool.Info().Name)
		}
	})
}
