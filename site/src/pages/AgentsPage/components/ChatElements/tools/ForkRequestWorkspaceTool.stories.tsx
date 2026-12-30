import type { Meta, StoryObj } from "@storybook/react-vite";
import { MockChatWorkspaceRequest } from "#/testHelpers/forkWorkspaceRequest";
import { withDashboardProvider } from "#/testHelpers/storybook";
import { Tool } from "./Tool";

const meta: Meta<typeof Tool> = {
	title: "pages/AgentsPage/ChatElements/tools/ForkRequestWorkspaceTool",
	component: Tool,
	args: {
		name: "request_workspace",
		status: "completed",
		args: { workspace_id: MockChatWorkspaceRequest.workspace.id },
		result: { workspace: MockChatWorkspaceRequest.workspace },
		isError: false,
	},
	parameters: { experiments: ["fork-workspace-reuse"] },
	decorators: [withDashboardProvider],
};
export default meta;
type Story = StoryObj<typeof Tool>;

export const Asked: Story = {};

export const Attached: Story = {
	args: {
		result: {
			workspace: MockChatWorkspaceRequest.workspace,
			outcome: "attached",
		},
	},
};
