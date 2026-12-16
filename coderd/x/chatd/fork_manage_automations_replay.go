package chatd

// This file is fork code: it makes a replayed manage_automations call return
// the automation that its first run created, behind the fork-tool-ordering
// experiment. When chatd stops in the middle of a tool batch, the next worker
// runs the whole batch again with the same tool call IDs. Without this
// wrapper each replay of a create or subscribe call creates one more
// automation.

import (
	"context"

	"charm.land/fantasy"

	"github.com/coder/coder/v2/coderd/x/chatd/chatautomation"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// forkReplaySafeAutomationsTool hands the tool call ID of a manage_automations
// call to chatautomation, which records the automation that a create or
// subscribe makes under that ID.
type forkReplaySafeAutomationsTool struct {
	fantasy.AgentTool
}

// withForkAutomationReplay wraps every manage_automations tool in tools with
// forkReplaySafeAutomationsTool when fork-tool-ordering is on.
func (p *Server) withForkAutomationReplay(tools []fantasy.AgentTool) []fantasy.AgentTool {
	if !p.experiments.Enabled(codersdk.ExperimentForkToolOrdering) {
		return tools
	}
	for i, tool := range tools {
		if tool.Info().Name == chatautomation.ToolName {
			tools[i] = forkReplaySafeAutomationsTool{AgentTool: tool}
		}
	}
	return tools
}

// Run marks the context with the tool call ID. A call without one runs at
// least once, as upstream.
func (t forkReplaySafeAutomationsTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	if callID, ok := workspacesdk.ToolCallIDFromContext(ctx); ok {
		ctx = chatautomation.WithForkToolCall(ctx, callID)
	}
	return t.AgentTool.Run(ctx, call)
}
