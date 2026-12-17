import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, screen, userEvent } from "storybook/test";
import { preferenceSettingsKey } from "#/api/queries/users";
import type * as TypesGen from "#/api/typesGenerated";
import { MockMCPServerConfig } from "#/testHelpers/chatEntities";
import { MockUserPreferenceSettings } from "#/testHelpers/entities";
import {
	withDashboardProvider,
	withProxyProvider,
} from "#/testHelpers/storybook";
import { AgentChatInput } from "./AgentChatInput";

const mockGitHubSignedOut: TypesGen.MCPServerConfig = {
	...MockMCPServerConfig,
	id: "mcp-github",
	display_name: "GitHub",
	slug: "github",
	availability: "default_on",
	auth_type: "oauth2",
	auth_connected: false,
	enabled: true,
};

const mockSlackRequiredSignedOut: TypesGen.MCPServerConfig = {
	...MockMCPServerConfig,
	id: "mcp-slack",
	display_name: "Slack",
	slug: "slack",
	availability: "force_on",
	auth_type: "oauth2",
	auth_connected: false,
	enabled: true,
};

const meta: Meta<typeof AgentChatInput> = {
	title: "pages/AgentsPage/ForkMCPAvailabilityNotice",
	component: AgentChatInput,
	decorators: [withDashboardProvider, withProxyProvider()],
	parameters: {
		experiments: ["fork-mcp-availability"],
		queries: [{ key: preferenceSettingsKey, data: MockUserPreferenceSettings }],
	},
	args: {
		onSend: fn(),
		onContentChange: fn(),
		onModelChange: fn(),
		onMCPSelectionChange: fn(),
		initialValue: "Summarize my open pull requests",
		isDisabled: false,
		isLoading: false,
		selectedModel: "model-config-1",
		modelOptions: [
			{
				id: "model-config-1",
				provider: "openai",
				model: "gpt-4o",
				displayName: "GPT-4o",
			},
		],
		modelSelectorPlaceholder: "Select model",
		hasModelOptions: true,
		isModelCatalogLoading: false,
		chatOrganizationId: "org-1",
		mcpServers: [mockGitHubSignedOut],
		selectedMCPServerIds: [mockGitHubSignedOut.id],
	},
};

export default meta;
type Story = StoryObj<typeof AgentChatInput>;

export const SignedOutServer: Story = {};

export const RequiredSignedOutServer: Story = {
	args: {
		mcpServers: [mockGitHubSignedOut, mockSlackRequiredSignedOut],
		selectedMCPServerIds: [mockGitHubSignedOut.id],
	},
};

export const SendHeld: Story = {
	play: async () => {
		await userEvent.click(await screen.findByRole("button", { name: "Send" }));
		await screen.findByRole("button", { name: "Send without it" });
	},
};

export const SendHeldWithRequiredServer: Story = {
	args: {
		mcpServers: [mockGitHubSignedOut, mockSlackRequiredSignedOut],
		selectedMCPServerIds: [mockGitHubSignedOut.id],
	},
	play: async () => {
		await userEvent.click(await screen.findByRole("button", { name: "Send" }));
		await screen.findByRole("button", { name: "Send without it" });
	},
};

export const SendHeldForRequiredServerOnly: Story = {
	args: {
		mcpServers: [mockSlackRequiredSignedOut],
		selectedMCPServerIds: [],
	},
	play: async () => {
		await userEvent.click(await screen.findByRole("button", { name: "Send" }));
		await screen.findByRole("button", { name: "Send anyway" });
	},
};

export const ExperimentOff: Story = {
	parameters: { experiments: [] },
};
