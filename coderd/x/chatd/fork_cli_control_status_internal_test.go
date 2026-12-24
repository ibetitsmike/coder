package chatd

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

func forkCLIControlStatusResult(name, text string) forkclitool.CallResult {
	return forkclitool.CallResult{
		ToolID:  forkCLIControlPauseToolID(name),
		Status:  forkclitool.CallCompleted,
		Content: []forkclitool.Content{{Type: "text", Text: text}},
	}
}

func TestForkCLIControlStatus(t *testing.T) {
	t.Parallel()

	failed := []struct {
		tool, text string
	}{
		{waitAgentToolName, `{"chat_id":"c","status":"error","last_error":"boom"}`},
		{taskToolName, `{"chat_id":"c","status":"error","report":"half done"}`},
		{runWorkflowToolName, `{"run_id":"r","status":"failed","error":"step failed"}`},
		{awaitWorkflowToolName, `{"run_id":"r","status":"failed","error":"step failed"}`},
		{awaitWorkflowToolName, `{"run_id":"r","status":"interrupted"}`},
		{awaitWorkflowToolName, `{"run_id":"r","status":"stopped"}`},
	}
	for _, tc := range failed {
		out := forkCLIControlStatus(forkCLIControlStatusResult(tc.tool, tc.text))
		require.Equal(t, forkclitool.CallError, out.Status, tc.tool)
		require.NotNil(t, out.Error, tc.tool)
		require.Equal(t, forkclitool.ErrorToolFailed, out.Error.Code, tc.tool)
		// The model gets the whole result, with the child or run ID.
		require.Equal(t, tc.text, out.Error.Message, tc.tool)
		require.Empty(t, out.Content, tc.tool)
		// A replay of the recorded completed result maps the same way.
		require.Equal(t, out, forkCLIControlStatus(forkCLIControlStatusResult(tc.tool, tc.text)))
	}

	kept := []forkclitool.CallResult{
		// A wait that timed out on work that still runs is a success.
		forkCLIControlStatusResult(waitAgentToolName, `{"chat_id":"c","status":"running","timed_out":true}`),
		forkCLIControlStatusResult(awaitWorkflowToolName, `{"run_id":"r","status":"running"}`),
		forkCLIControlStatusResult(runWorkflowToolName, `{"run_id":"r","status":"running"}`),
		forkCLIControlStatusResult(waitAgentToolName, `{"chat_id":"c","status":"waiting","report":"done"}`),
		forkCLIControlStatusResult(taskToolName, `{"chat_id":"c","status":"waiting","report":"done"}`),
		forkCLIControlStatusResult(awaitWorkflowToolName, `{"run_id":"r","status":"completed"}`),
		// Another tool keeps its result whatever its status says.
		forkCLIControlStatusResult("list_agents", `{"status":"error"}`),
		forkCLIControlStatusResult(spawnAgentToolName, `{"chat_id":"c","status":"error"}`),
		// A result that is not a JSON object is not a status.
		forkCLIControlStatusResult(waitAgentToolName, "error"),
		forkCLIControlStatusResult(waitAgentToolName, ""),
		// A call that did not complete keeps its own error.
		{
			ToolID: forkCLIControlPauseToolID(waitAgentToolName),
			Status: forkclitool.CallUncertain,
			Error:  forkclitool.NewError(forkclitool.ErrorUncertain, "lost"),
		},
	}
	for _, in := range kept {
		require.Equal(t, in, forkCLIControlStatus(in))
	}
}

// forkCLIControlStatusTool answers wait_agent with a fixed result.
type forkCLIControlStatusTool struct {
	fantasy.AgentTool
	text string
}

func (t forkCLIControlStatusTool) Run(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return fantasy.NewTextResponse(t.text), nil
}

// TestForkCLIControlStepStatus runs wait_agent from bash: a child that ended
// in error answers the bash call with an error that holds the full result,
// and a wait that timed out on a running child stays a success. The journal
// keeps the completed result either way.
func TestForkCLIControlStepStatus(t *testing.T) {
	t.Parallel()
	child := uuid.New()
	for _, tc := range []struct {
		name, text string
		isError    bool
	}{
		{"Error", `{"chat_id":"` + child.String() + `","last_error":"boom","status":"error","title":"t","type":"general"}`, true},
		{"TimedOut", `{"chat_id":"` + child.String() + `","status":"running","timed_out":true,"title":"t","type":"general"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				control: forkCLIControlScope(),
				steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool wait_agent --chat_id "+child.String())},
				wrapControl: func(tool fantasy.AgentTool) fantasy.AgentTool {
					if tool.Info().Name != waitAgentToolName {
						return tool
					}
					return forkCLIControlStatusTool{AgentTool: tool, text: tc.text}
				},
			})
			f.wait(t, database.ChatStatusWaiting)
			results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
			require.Len(t, results, 1)
			require.Equal(t, tc.isError, results[0].IsError)
			require.Contains(t, string(results[0].Result), child.String())
			streams := f.streams()
			require.Len(t, streams, 2)
			require.Contains(t, promptLoadRequestText(t, streams[1]), child.String())
			rows := f.controlRows(t)
			require.Len(t, rows, 1)
			require.Equal(t, forkCLIControlPauseToolID(waitAgentToolName), rows[0].ToolID)
			require.Equal(t, string(forkclitool.EventCompleted), rows[0].State)
		})
	}
}
