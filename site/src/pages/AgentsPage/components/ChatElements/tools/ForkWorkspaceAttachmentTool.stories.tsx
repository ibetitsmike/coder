import type { Meta, StoryObj } from "@storybook/react-vite";
import { reactRouterParameters } from "storybook-addon-remix-react-router";
import { getAuthorizationKey } from "#/api/queries/authCheck";
import { chatEntityKey } from "#/api/queries/chats";
import { forkWorkspaceActiveChatsKey } from "#/api/queries/forkChatScratch";
import { chatWorkspaceAttachmentsKey } from "#/api/queries/forkWorkspaceReuse";
import type { ForkChatWorkspaceAttachmentRequest } from "#/api/typesGenerated";
import { MockChat } from "#/testHelpers/chatEntities";
import { MockDefaultOrganization, MockUserOwner } from "#/testHelpers/entities";
import {
	withAuthProvider,
	withDashboardProvider,
} from "#/testHelpers/storybook";
import { Tool } from "./Tool";

const chatId = "11111111-1111-4111-8111-111111111111";
const toolCallId = "call-attach-1";
const workspaceId = "22222222-2222-4222-8222-222222222222";

const workspace = {
	id: workspaceId,
	name: "dev",
	owner_username: "alice",
	template_name: "docker",
	status: "running",
};

const result = (status: string) => ({
	status,
	confirmation_required: true,
	workspace,
});

const row = (
	status: ForkChatWorkspaceAttachmentRequest["status"],
	extra: Partial<ForkChatWorkspaceAttachmentRequest> = {},
): ForkChatWorkspaceAttachmentRequest => ({
	tool_call_id: toolCallId,
	organization_id: MockChat.organization_id,
	workspace_id: workspaceId,
	workspace_owner_username: "alice",
	workspace_name: "dev",
	template_name: "docker",
	confirmation_required: true,
	status,
	created_at: "2024-01-01T00:00:00Z",
	...extra,
});

/**
 * Each story seeds the chat, its update check, the attachment rows and the
 * shared workspace check. The withQuery decorator's staleTime is Infinity, so
 * the seeds are served without a fetch.
 */
const queries = (
	rows: ForkChatWorkspaceAttachmentRequest[],
	chatStatus: typeof MockChat.status = "waiting",
) => [
	{
		key: chatEntityKey(chatId),
		data: { ...MockChat, id: chatId, status: chatStatus },
	},
	{
		key: getAuthorizationKey({
			checks: {
				canUpdateChat: {
					object: {
						resource_type: "chat",
						owner_id: MockChat.owner_id,
						organization_id: MockChat.organization_id,
					},
					action: "update",
				},
			},
		}),
		data: { canUpdateChat: true },
	},
	{ key: chatWorkspaceAttachmentsKey(chatId), data: rows },
	{
		key: forkWorkspaceActiveChatsKey(workspaceId, chatId),
		data: { other_active_chats: true },
	},
];

const meta: Meta<typeof Tool> = {
	title: "pages/AgentsPage/ChatElements/tools/ForkWorkspaceAttachmentTool",
	component: Tool,
	args: {
		name: "request_workspace_attachment",
		toolCallId,
		status: "completed",
		args: { workspace_id: workspaceId, workspace: "alice/dev" },
		result: result("pending"),
		isError: false,
		organizationId: MockChat.organization_id,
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
		queries: queries([row("pending")]),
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
export const Pending: Story = {};

/** A running chat keeps the buttons disabled until it stops. */
export const PendingWhileChatRuns: Story = {
	parameters: { queries: queries([row("pending")], "running") },
};

export const Attached: Story = {
	args: { result: result("attached") },
	parameters: { queries: queries([row("attached")]) },
};

export const Declined: Story = {
	args: { result: result("denied") },
	parameters: { queries: queries([row("denied")]) },
};

/** The fresh check at attachment refused the target. */
export const Refused: Story = {
	args: { result: result("refused") },
	parameters: { queries: queries([row("refused")]) },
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
