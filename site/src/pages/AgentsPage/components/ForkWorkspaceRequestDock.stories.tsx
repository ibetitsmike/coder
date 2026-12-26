import type { Meta, StoryObj } from "@storybook/react-vite";
import { spyOn, userEvent, within } from "storybook/test";
import { API } from "#/api/api";
import { chatWorkspaceRequestKey } from "#/api/queries/forkWorkspaceRequest";
import { MockChat } from "#/testHelpers/chatEntities";
import { mockApiError } from "#/testHelpers/entities";
import { MockChatWorkspaceRequest } from "#/testHelpers/forkWorkspaceRequest";
import { withDashboardProvider } from "#/testHelpers/storybook";
import { ForkWorkspaceRequestDock } from "./ForkWorkspaceRequestDock";

const meta: Meta<typeof ForkWorkspaceRequestDock> = {
	title: "pages/AgentsPage/ForkWorkspaceRequestDock",
	component: ForkWorkspaceRequestDock,
	decorators: [withDashboardProvider],
	args: {
		chat: MockChat,
		chatStatus: "waiting",
		isReadOnly: false,
		canAnswer: true,
	},
	parameters: {
		experiments: ["fork-workspace-reuse"],
		queries: [
			{
				key: chatWorkspaceRequestKey(MockChat.id),
				data: MockChatWorkspaceRequest,
			},
		],
	},
};

export default meta;
type Story = StoryObj<typeof ForkWorkspaceRequestDock>;

export const OwnWorkspace: Story = {};

export const SharedAndInUse: Story = {
	parameters: {
		experiments: ["fork-workspace-reuse", "fork-chat-scratch"],
		queries: [
			{
				key: chatWorkspaceRequestKey(MockChat.id),
				data: {
					...MockChatWorkspaceRequest,
					workspace: { ...MockChatWorkspaceRequest.workspace, shared: true },
				},
			},
		],
	},
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockResolvedValue({
			data: { other_active_chats: true },
		});
	},
};

const approve: Story["play"] = async ({ canvasElement }) => {
	await userEvent.click(
		await within(canvasElement).findByRole("button", { name: "Approve" }),
	);
};

export const Sending: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "post").mockReturnValue(
			new Promise(() => {}),
		);
	},
	play: approve,
};

export const AnswersDisabled: Story = { args: { canAnswer: false } };

export const Refused: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockResolvedValue({
			data: MockChatWorkspaceRequest,
		});
		spyOn(API.getAxiosInstance(), "post").mockRejectedValue(
			mockApiError({
				message:
					"This chat cannot use the workspace any more. Nothing was changed.",
			}),
		);
	},
	play: approve,
};

export const LoadFailed: Story = {
	parameters: { queries: [] },
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockRejectedValue(
			mockApiError({ message: "Failed to read the request." }),
		);
	},
};

/** Each answer loads the request again. */
export const RefreshFailed: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockRejectedValue(
			mockApiError({ message: "Failed to read the request." }),
		);
		spyOn(API.getAxiosInstance(), "post").mockResolvedValue({});
	},
	play: approve,
};

export const RefusedAndRefreshFailed: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockRejectedValue(
			mockApiError({ message: "Failed to read the request." }),
		);
		spyOn(API.getAxiosInstance(), "post").mockRejectedValue(
			mockApiError({
				message:
					"This chat cannot use the workspace any more. Nothing was changed.",
			}),
		);
	},
	play: approve,
};
