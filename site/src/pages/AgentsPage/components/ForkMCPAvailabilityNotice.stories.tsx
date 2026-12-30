import type { Meta, StoryObj } from "@storybook/react-vite";
import { useQuery } from "react-query";
import { fn, screen, spyOn, userEvent } from "storybook/test";
import { API } from "#/api/api";
import { mcpServerConfigs } from "#/api/queries/chats";
import { preferenceSettingsKey } from "#/api/queries/users";
import type * as TypesGen from "#/api/typesGenerated";
import { MockMCPServerConfig } from "#/testHelpers/chatEntities";
import { MockPersonalModelOptions } from "#/testHelpers/chatModels";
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
	auth_type: "oauth2",
	auth_connected: false,
};

const mockSlackRequiredSignedOut: TypesGen.MCPServerConfig = {
	...mockGitHubSignedOut,
	id: "mcp-slack",
	display_name: "Slack",
	availability: "force_on",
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
		selectedModel: MockPersonalModelOptions[0].id,
		modelOptions: MockPersonalModelOptions,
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

export const RequiredAndSelectedServers: Story = {
	args: {
		mcpServers: [mockGitHubSignedOut, mockSlackRequiredSignedOut],
	},
};

export const Reconnecting: Story = {
	args: RequiredAndSelectedServers.args,
	beforeEach: () => {
		const iframe = document.createElement("iframe");
		iframe.hidden = true;
		document.body.append(iframe);
		spyOn(window, "open").mockReturnValue(iframe.contentWindow);
		return () => iframe.remove();
	},
	play: async () => {
		await userEvent.click(
			await screen.findByRole("button", { name: "Reconnect GitHub" }),
		);
	},
};

export const SendHeld: Story = {
	play: async () => {
		await userEvent.click(await screen.findByRole("button", { name: "Send" }));
	},
};

export const SendHeldWithRequiredServer: Story = {
	args: RequiredAndSelectedServers.args,
	play: SendHeld.play,
};

export const SendHeldForRequiredServerOnly: Story = {
	args: { mcpServers: [mockSlackRequiredSignedOut] },
	play: SendHeld.play,
};

export const WaitingForServerList: Story = {
	args: { mcpServers: [] },
	beforeEach: () => {
		spyOn(API.experimental, "getMCPServerConfigs").mockReturnValue(
			new Promise(() => {}),
		);
	},
	decorators: [
		(Story) => {
			useQuery(mcpServerConfigs("org-1"));
			return <Story />;
		},
	],
};

export const ExperimentOff: Story = {
	parameters: { experiments: [] },
};
