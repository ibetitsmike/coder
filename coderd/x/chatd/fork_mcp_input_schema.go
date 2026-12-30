package chatd

// This file is fork code: it keeps the full input schema of each pinned
// workspace MCP tool, which workspaceMCPToolInfosFromResources reduces to
// properties and required.

import (
	"charm.land/fantasy"

	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
)

// forkWithWorkspaceMCPInputSchemas attaches the full pushed input schemas
// to the workspace MCP tools built from resources.
func forkWithWorkspaceMCPInputSchemas(tools []fantasy.AgentTool, resources []database.ChatContextResource) []fantasy.AgentTool {
	return chattool.ForkWithInputSchemas(tools, forkWorkspaceMCPInputSchemas(resources))
}

// forkWorkspaceMCPInputSchemas returns the full input schema of every tool
// in the OK mcp_server resources, keyed by "<server>__<tool>". It reads the
// resources the same way workspaceMCPToolInfosFromResources does.
func forkWorkspaceMCPInputSchemas(resources []database.ChatContextResource) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, r := range resources {
		if r.BodyKind != database.WorkspaceAgentContextBodyKindMcpServer ||
			r.Status != database.WorkspaceAgentContextResourceStatusOk {
			continue
		}
		var decoded agentproto.MCPServerBody
		if err := contextBodyUnmarshalOptions.Unmarshal(r.Body, &decoded); err != nil {
			continue
		}
		server := decoded.GetServerName()
		if server == "" {
			server = r.Source
		}
		for _, t := range decoded.GetTools() {
			if t.GetName() == "" || t.GetInputSchema() == nil {
				continue
			}
			out[server+mcpToolNameSeparator+t.GetName()] = t.GetInputSchema().AsMap()
		}
	}
	return out
}
