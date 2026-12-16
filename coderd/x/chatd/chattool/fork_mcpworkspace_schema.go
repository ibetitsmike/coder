package chattool

// This file is fork code: it keeps the full input schema of a workspace MCP
// tool, which the pinned tool infos reduce to properties and required.

import "charm.land/fantasy"

// ForkInputSchema returns the full input schema the workspace agent pushed,
// or nil. Callers must not modify it.
func (t *WorkspaceMCPTool) ForkInputSchema() map[string]any {
	return t.forkInputSchema
}

// ForkWithInputSchemas attaches full input schemas, keyed by the
// "<server>__<tool>" routing name, to the workspace MCP tools in tools.
func ForkWithInputSchemas(tools []fantasy.AgentTool, schemas map[string]map[string]any) []fantasy.AgentTool {
	for _, tool := range tools {
		if w, ok := tool.(*WorkspaceMCPTool); ok {
			w.forkInputSchema = schemas[w.routingName]
		}
	}
	return tools
}
