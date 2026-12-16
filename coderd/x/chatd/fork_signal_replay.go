package chatd

// This file is fork code: it makes a replayed process_signal call get the
// response of its first run instead of signaling again, behind the
// fork-tool-ordering experiment. The agent already runs each request that
// carries a chat ID and a tool call ID once and answers a repeat with the
// saved response. Upstream sends the tool call ID only with the requests of
// execute, write_file and edit_files, so this wrapper asks SignalProcess to
// send it too.

import (
	"context"

	"charm.land/fantasy"

	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

const processSignalToolName = "process_signal"

// forkReplaySafeSignalTool marks the context of a process_signal call so
// that SignalProcess sends the call's tool call ID.
type forkReplaySafeSignalTool struct {
	fantasy.AgentTool
}

func (t forkReplaySafeSignalTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return t.AgentTool.Run(workspacesdk.WithForkSignalToolCall(ctx), call)
}

// withForkReplaySafeSignal wraps every process_signal tool in tools with
// forkReplaySafeSignalTool when fork-tool-ordering is on.
func (p *Server) withForkReplaySafeSignal(tools []fantasy.AgentTool) []fantasy.AgentTool {
	if !p.experiments.Enabled(codersdk.ExperimentForkToolOrdering) {
		return tools
	}
	for i, tool := range tools {
		if tool.Info().Name == processSignalToolName {
			tools[i] = forkReplaySafeSignalTool{AgentTool: tool}
		}
	}
	return tools
}
