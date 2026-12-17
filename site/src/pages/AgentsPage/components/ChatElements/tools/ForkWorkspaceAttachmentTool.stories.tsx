import type { Meta, StoryObj } from "@storybook/react-vite";
import { spyOn, userEvent, within } from "storybook/test";
import { reactRouterParameters } from "storybook-addon-remix-react-router";
import { API } from "#/api/api";
import { getAuthorizationKey } from "#/api/queries/authCheck";
import { chatEntityKey } from "#/api/queries/chats";
import { forkWorkspaceActiveChatsKey } from "#/api/queries/forkChatScratch";
import { chatWorkspaceAttachmentsKey } from "#/api/queries/forkWorkspaceReuse";
import {
	MockDefaultOrganization,
	MockUserMember,
	MockUserOwner,
	mockApiError,
} from "#/testHelpers/entities";
import {
	MockForkWorkspaceAttachmentChat,
	MockForkWorkspaceAttachmentChatUpdateCheck,
	MockForkWorkspaceAttachmentRequest,
	MockForkWorkspaceAttachmentResult,
} from "#/testHelpers/forkWorkspaceReuse";
import {
	withAuthProvider,
	withDashboardProvider,
} from "#/testHelpers/storybook";
import { Tool } from "./Tool";

const chatId = MockForkWorkspaceAttachmentChat.id;
const workspaceId = MockForkWorkspaceAttachmentRequest.workspace_id;

const meta: Meta<typeof Tool> = {
	title: "pages/AgentsPage/ChatElements/tools/ForkWorkspaceAttachmentTool",
	component: Tool,
	args: {
		name: "request_workspace_attachment",
		toolCallId: MockForkWorkspaceAttachmentRequest.tool_call_id,
		status: "completed",
		args: { workspace_id: workspaceId, workspace: "alice/dev" },
		result: MockForkWorkspaceAttachmentResult,
		isError: false,
		organizationId: MockForkWorkspaceAttachmentChat.organization_id,
		mcpServers: [],
		subagentTitles: new Map(),
		subagentVariants: new Map(),
		shellToolDisplayMode: "auto",
		codeDiffDisplayMode: "auto",
	},
	parameters: {
		experiments: ["fork-workspace-reuse", "fork-chat-scratch"],
		user: MockUserOwner,
		organizations: [MockDefaultOrganization],
		reactRouter: reactRouterParameters({
			location: { pathParams: { agentId: chatId } },
			routing: { path: "/agents/:agentId" },
		}),
	},
	decorators: [
		(Story) => (
			<div className="mx-auto w-full max-w-3xl py-6 font-sans text-xs">
				<Story />
			</div>
		),
		withAuthProvider,
		withDashboardProvider,
	],
};
export default meta;
type Story = StoryObj<typeof Tool>;

/** The owner sees the exact target, the shared warning and both buttons. */
export const Pending: Story = {
	parameters: {
		queries: [
			{
				key: chatEntityKey(chatId),
				data: MockForkWorkspaceAttachmentChat,
			},
			{
				key: getAuthorizationKey(MockForkWorkspaceAttachmentChatUpdateCheck),
				data: { canUpdateChat: true },
			},
			{
				key: chatWorkspaceAttachmentsKey(chatId),
				data: [MockForkWorkspaceAttachmentRequest],
			},
			{
				key: forkWorkspaceActiveChatsKey(workspaceId, chatId),
				data: { other_active_chats: true },
			},
		],
	},
};

/** A running chat keeps the buttons disabled until it stops. */
export const PendingWhileChatRuns: Story = {
	parameters: {
		queries: [
			{
				key: chatEntityKey(chatId),
				data: { ...MockForkWorkspaceAttachmentChat, status: "running" },
			},
			{
				key: getAuthorizationKey(MockForkWorkspaceAttachmentChatUpdateCheck),
				data: { canUpdateChat: true },
			},
			{
				key: chatWorkspaceAttachmentsKey(chatId),
				data: [MockForkWorkspaceAttachmentRequest],
			},
			{
				key: forkWorkspaceActiveChatsKey(workspaceId, chatId),
				data: { other_active_chats: false },
			},
		],
	},
};

/** A viewer who does not own the chat sees the target but no buttons. */
export const PendingForAnotherViewer: Story = {
	parameters: {
		user: MockUserMember,
		queries: [
			{
				key: chatEntityKey(chatId),
				data: MockForkWorkspaceAttachmentChat,
			},
			{
				key: getAuthorizationKey(MockForkWorkspaceAttachmentChatUpdateCheck),
				data: { canUpdateChat: true },
			},
			{
				key: chatWorkspaceAttachmentsKey(chatId),
				data: [MockForkWorkspaceAttachmentRequest],
			},
			{
				key: forkWorkspaceActiveChatsKey(workspaceId, chatId),
				data: { other_active_chats: false },
			},
		],
	},
};

/**
 * The result still says pending, but the stored request was declined, so the
 * card follows the stored request and offers no buttons.
 */
export const StoredRequestAnswered: Story = {
	parameters: {
		queries: [
			{
				key: chatEntityKey(chatId),
				data: MockForkWorkspaceAttachmentChat,
			},
			{
				key: getAuthorizationKey(MockForkWorkspaceAttachmentChatUpdateCheck),
				data: { canUpdateChat: true },
			},
			{
				key: chatWorkspaceAttachmentsKey(chatId),
				data: [{ ...MockForkWorkspaceAttachmentRequest, status: "denied" }],
			},
		],
	},
};

/** Only a stored request is answerable, so a result alone shows no buttons. */
export const RequestNotStored: Story = {
	parameters: {
		queries: [
			{
				key: chatEntityKey(chatId),
				data: MockForkWorkspaceAttachmentChat,
			},
			{
				key: getAuthorizationKey(MockForkWorkspaceAttachmentChatUpdateCheck),
				data: { canUpdateChat: true },
			},
			{ key: chatWorkspaceAttachmentsKey(chatId), data: [] },
		],
	},
};

/** The server refused the answer, so the card shows its reason. */
export const AnswerRefused: Story = {
	parameters: {
		queries: [
			{
				key: chatEntityKey(chatId),
				data: MockForkWorkspaceAttachmentChat,
			},
			{
				key: getAuthorizationKey(MockForkWorkspaceAttachmentChatUpdateCheck),
				data: { canUpdateChat: true },
			},
			{
				key: chatWorkspaceAttachmentsKey(chatId),
				data: [MockForkWorkspaceAttachmentRequest],
			},
			{
				key: forkWorkspaceActiveChatsKey(workspaceId, chatId),
				data: { other_active_chats: false },
			},
		],
	},
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "post").mockRejectedValue(
			mockApiError({
				message:
					"This attachment request was already answered or was replaced.",
			}),
		);
		spyOn(API.getAxiosInstance(), "get").mockReturnValue(new Promise(() => {}));
	},
	play: async ({ canvasElement }) => {
		await userEvent.click(
			await within(canvasElement).findByRole("button", {
				name: "Attach alice/dev",
			}),
		);
	},
};

export const Attached: Story = {
	args: {
		result: { ...MockForkWorkspaceAttachmentResult, status: "attached" },
	},
	parameters: {
		queries: [
			{
				key: chatEntityKey(chatId),
				data: MockForkWorkspaceAttachmentChat,
			},
			{
				key: getAuthorizationKey(MockForkWorkspaceAttachmentChatUpdateCheck),
				data: { canUpdateChat: true },
			},
			{
				key: chatWorkspaceAttachmentsKey(chatId),
				data: [{ ...MockForkWorkspaceAttachmentRequest, status: "attached" }],
			},
		],
	},
};

export const Declined: Story = {
	args: {
		result: { ...MockForkWorkspaceAttachmentResult, status: "denied" },
	},
	parameters: {
		queries: [
			{
				key: chatEntityKey(chatId),
				data: MockForkWorkspaceAttachmentChat,
			},
			{
				key: getAuthorizationKey(MockForkWorkspaceAttachmentChatUpdateCheck),
				data: { canUpdateChat: true },
			},
			{
				key: chatWorkspaceAttachmentsKey(chatId),
				data: [{ ...MockForkWorkspaceAttachmentRequest, status: "denied" }],
			},
		],
	},
};

/** The fresh check at attachment refused the target. */
export const Refused: Story = {
	args: {
		result: { ...MockForkWorkspaceAttachmentResult, status: "refused" },
	},
	parameters: {
		queries: [
			{
				key: chatEntityKey(chatId),
				data: MockForkWorkspaceAttachmentChat,
			},
			{
				key: getAuthorizationKey(MockForkWorkspaceAttachmentChatUpdateCheck),
				data: { canUpdateChat: true },
			},
			{
				key: chatWorkspaceAttachmentsKey(chatId),
				data: [{ ...MockForkWorkspaceAttachmentRequest, status: "refused" }],
			},
		],
	},
};

/** With fork-workspace-reuse off, the generic tool card renders instead. */
export const ExperimentDisabled: Story = {
	parameters: { experiments: ["fork-chat-scratch"] },
};

export const Running: Story = {
	args: { status: "running", result: undefined },
};

export const Failed: Story = {
	args: {
		status: "error",
		isError: true,
		result: { error: "workspace reuse is disabled" },
	},
};
