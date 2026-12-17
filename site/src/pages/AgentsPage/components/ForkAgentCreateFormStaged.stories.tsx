// This file is fork code for the fork-staged-attachments experiment.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, spyOn, userEvent, within } from "storybook/test";
import { API } from "#/api/api";
import {
	MockChatModel,
	MockChatModelProviderDescriptor,
	MockUnsetUserChatPersonalModelOverrides,
} from "#/testHelpers/chatModels";
import {
	MockDefaultOrganization,
	MockUserPreferenceSettings,
} from "#/testHelpers/entities";
import { withDashboardProvider } from "#/testHelpers/storybook";
import { AgentCreateForm } from "./AgentCreateForm";
import { AgentCreateFormFrame } from "./AgentCreateFormFrame";

const meta: Meta<typeof AgentCreateForm> = {
	title: "pages/AgentsPage/ForkAgentCreateFormStaged",
	component: AgentCreateForm,
	decorators: [
		(Story) => (
			<AgentCreateFormFrame>
				<Story />
			</AgentCreateFormFrame>
		),
		withDashboardProvider,
	],
	args: {
		onCreateChat: fn(),
		isCreating: false,
		createError: undefined,
		canCreateChat: true,
		workspaceCount: 0,
		workspaceOptions: [],
		workspacesError: undefined,
		isWorkspacesLoading: false,
	},
	parameters: { experiments: ["fork-staged-attachments"] },
	beforeEach: () => {
		localStorage.clear();
		spyOn(API.experimental, "getMCPServerConfigs").mockResolvedValue([]);
		spyOn(API.experimental, "getChatProjects").mockResolvedValue([]);
		spyOn(API, "getAIProviders").mockResolvedValue([]);
		spyOn(API.experimental, "getChatModels").mockResolvedValue({
			models: [
				{
					...MockChatModel,
					organization_id: MockDefaultOrganization.id,
					is_default: true,
				},
			],
			providers: [MockChatModelProviderDescriptor],
			unsupported_providers: [],
		});
		spyOn(
			API.experimental,
			"getUserChatPersonalModelOverrides",
		).mockResolvedValue(MockUnsetUserChatPersonalModelOverrides);
		spyOn(API, "getUserPreferenceSettings").mockResolvedValue(
			MockUserPreferenceSettings,
		);
	},
};

export default meta;
type Story = StoryObj<typeof AgentCreateForm>;

/** A file that needs a workspace waits on a new chat without one. */
export const QueuedWithoutWorkspace: Story = {
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await userEvent.upload(
			await canvas.findByTestId("chat-attachment-file-input"),
			new File([new Uint8Array([0x50, 0x4b, 3, 4])], "bundle.zip", {
				type: "application/zip",
			}),
		);
	},
};
