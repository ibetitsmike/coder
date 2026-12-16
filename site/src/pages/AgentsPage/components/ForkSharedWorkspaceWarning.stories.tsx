import type { Meta, StoryObj } from "@storybook/react-vite";
import { screen, spyOn } from "storybook/test";
import { API } from "#/api/api";
import { MockWorkspace, mockApiError } from "#/testHelpers/entities";
import { withDashboardProvider } from "#/testHelpers/storybook";
import { ForkSharedWorkspaceWarning } from "./ForkSharedWorkspaceWarning";

const meta: Meta<typeof ForkSharedWorkspaceWarning> = {
	title: "pages/AgentsPage/ForkSharedWorkspaceWarning",
	component: ForkSharedWorkspaceWarning,
	decorators: [withDashboardProvider],
	parameters: {
		experiments: ["fork-chat-scratch"],
	},
	args: {
		workspaceId: MockWorkspace.id,
	},
};

export default meta;
type Story = StoryObj<typeof ForkSharedWorkspaceWarning>;

export const SharedWorkspace: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockResolvedValue({
			data: { other_active_chats: true },
		});
	},
	play: async () => {
		await screen.findByRole("button", { name: "Don't show again" });
	},
};

export const Checking: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockReturnValue(new Promise(() => {}));
	},
	play: async () => {
		await screen.findByRole("status");
	},
};

export const CheckFailed: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockRejectedValue(
			mockApiError({ message: "Failed to check the workspace." }),
		);
	},
	play: async () => {
		await screen.findByRole("button", { name: "Retry" });
	},
};
