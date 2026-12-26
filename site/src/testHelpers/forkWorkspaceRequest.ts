import type { ChatWorkspaceRequest } from "#/api/typesGenerated";

export const MockChatWorkspaceRequest: ChatWorkspaceRequest = {
	tool_call_id: "call-1",
	workspace: {
		id: "workspace-1",
		name: "api-dev",
		owner: "alice",
		template: "docker",
		status: "running",
	},
};
