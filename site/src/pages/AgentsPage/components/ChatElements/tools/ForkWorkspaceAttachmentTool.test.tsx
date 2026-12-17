import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { type QueryClient, QueryClientProvider } from "react-query";
import { createMemoryRouter, RouterProvider } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { API } from "#/api/api";
import * as forkChatScratchApi from "#/api/forkChatScratch";
import * as forkWorkspaceReuseApi from "#/api/forkWorkspaceReuse";
import { chatEntityKey } from "#/api/queries/chats";
import { chatWorkspaceAttachmentsKey } from "#/api/queries/forkWorkspaceReuse";
import type {
	Chat,
	Experiment,
	ForkChatWorkspaceAttachmentRequest,
} from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
	MockUserOwner,
	mockApiError,
} from "#/testHelpers/entities";
import { seedChatWriteAccess } from "#/testHelpers/forkWorkflows";
import {
	MockForkWorkspaceAttachmentChat,
	MockForkWorkspaceAttachmentRequest,
	MockForkWorkspaceAttachmentResult,
} from "#/testHelpers/forkWorkspaceReuse";
import {
	createTestQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import { forkSharedWorkspaceWarningStorageKey } from "../../ForkSharedWorkspaceWarning";
import { Tool } from "./Tool";

const auth = vi.hoisted(() => ({ user: { id: "" } }));
vi.mock("#/hooks/useAuthenticated", () => ({
	useAuthenticated: () => ({ user: auth.user, permissions: {} }),
}));

const chatId = MockForkWorkspaceAttachmentChat.id;
const toolCallId = MockForkWorkspaceAttachmentRequest.tool_call_id;
const workspaceId = MockForkWorkspaceAttachmentRequest.workspace_id;

type SetupOptions = {
	experiments?: Experiment[];
	chatStatus?: Chat["status"];
	otherActiveChats?: boolean;
};

const setup = ({
	experiments = ["fork-workspace-reuse"],
	chatStatus = "waiting",
	otherActiveChats = false,
}: SetupOptions = {}) => {
	auth.user = MockUserOwner;
	const queryClient: QueryClient = createTestQueryClient();
	const chat: Chat = { ...MockForkWorkspaceAttachmentChat, status: chatStatus };
	seedChatWriteAccess(queryClient, chatId, true);
	queryClient.setQueryData(chatEntityKey(chatId), chat);
	let stored: ForkChatWorkspaceAttachmentRequest[] = [
		MockForkWorkspaceAttachmentRequest,
	];
	const list = vi
		.spyOn(forkWorkspaceReuseApi, "getChatWorkspaceAttachments")
		.mockImplementation(async () => stored);
	const decide = vi
		.spyOn(forkWorkspaceReuseApi, "decideChatWorkspaceAttachment")
		.mockImplementation(async (_chatId, req) => {
			const answered: ForkChatWorkspaceAttachmentRequest = {
				...MockForkWorkspaceAttachmentRequest,
				status: req.approve ? "attached" : "denied",
			};
			stored = [answered];
			return answered;
		});
	const getChat = vi.spyOn(API.experimental, "getChat").mockResolvedValue(chat);
	const activeChats = vi
		.spyOn(forkChatScratchApi, "getForkWorkspaceActiveChats")
		.mockResolvedValue({ other_active_chats: otherActiveChats });
	const router = createMemoryRouter(
		[
			{
				path: "/agents/:agentId",
				element: (
					<Tool
						name="request_workspace_attachment"
						toolCallId={toolCallId}
						status="completed"
						args={{ workspace_id: workspaceId, workspace: "alice/dev" }}
						result={JSON.stringify(MockForkWorkspaceAttachmentResult)}
						isError={false}
						organizationId={MockForkWorkspaceAttachmentChat.organization_id}
						mcpServers={[]}
						subagentTitles={new Map()}
						subagentVariants={new Map()}
						shellToolDisplayMode="auto"
						codeDiffDisplayMode="auto"
					/>
				),
			},
		],
		{ initialEntries: [`/agents/${chatId}`] },
	);
	renderComponent(
		<QueryClientProvider client={queryClient}>
			<DashboardContext.Provider
				value={{
					entitlements: MockEntitlements,
					experiments,
					appearance: MockAppearanceConfig,
					buildInfo: MockBuildInfo,
					organizations: [MockDefaultOrganization],
					showOrganizations: false,
					canViewOrganizationSettings: false,
				}}
			>
				<RouterProvider router={router} />
			</DashboardContext.Provider>
		</QueryClientProvider>,
	);
	return {
		queryClient,
		list,
		decide,
		getChat,
		activeChats,
		user: userEvent.setup(),
	};
};

beforeEach(() => {
	localStorage.clear();
});

afterEach(() => {
	vi.restoreAllMocks();
	localStorage.clear();
});

describe("ForkWorkspaceAttachmentTool", () => {
	it("approves the stored request's workspace and reloads the request and chat", async () => {
		const { queryClient, decide, getChat, user } = setup();

		await user.click(
			await screen.findByRole("button", { name: "Attach alice/dev" }),
		);

		await waitFor(() =>
			expect(decide).toHaveBeenCalledWith(chatId, {
				tool_call_id: toolCallId,
				workspace_id: workspaceId,
				approve: true,
			}),
		);
		expect(decide).toHaveBeenCalledTimes(1);
		await waitFor(() =>
			expect(
				queryClient.getQueryData(chatWorkspaceAttachmentsKey(chatId)),
			).toEqual([
				{ ...MockForkWorkspaceAttachmentRequest, status: "attached" },
			]),
		);
		expect(getChat).toHaveBeenCalledWith(chatId, expect.anything());
	});

	it("declines", async () => {
		const { queryClient, decide, user } = setup();

		await user.click(await screen.findByRole("button", { name: "Decline" }));

		await waitFor(() =>
			expect(decide).toHaveBeenCalledWith(chatId, {
				tool_call_id: toolCallId,
				workspace_id: workspaceId,
				approve: false,
			}),
		);
		await waitFor(() =>
			expect(
				queryClient.getQueryData(chatWorkspaceAttachmentsKey(chatId)),
			).toEqual([{ ...MockForkWorkspaceAttachmentRequest, status: "denied" }]),
		);
	});

	it("sends no answer while the chat runs", async () => {
		const { decide, user } = setup({ chatStatus: "running" });

		await user.click(
			await screen.findByRole("button", { name: "Attach alice/dev" }),
		);
		await user.click(screen.getByRole("button", { name: "Decline" }));

		expect(decide).not.toHaveBeenCalled();
	});

	it("reloads the request and chat after a refused answer", async () => {
		const { list, decide, getChat, user } = setup();
		decide.mockRejectedValueOnce({
			...mockApiError({
				message:
					"This attachment request was already answered or was replaced.",
			}),
			status: 409,
		});

		await user.click(
			await screen.findByRole("button", { name: "Attach alice/dev" }),
		);

		await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
		expect(getChat).toHaveBeenCalledWith(chatId, expect.anything());
	});

	it("requests nothing while fork-workspace-reuse is off", async () => {
		const { list, activeChats } = setup({ experiments: ["fork-chat-scratch"] });

		await new Promise((resolve) => setTimeout(resolve, 0));
		expect(list).not.toHaveBeenCalled();
		expect(activeChats).not.toHaveBeenCalled();
	});

	it("checks the proposed workspace for other active chats on mount", async () => {
		const { activeChats } = setup({
			experiments: ["fork-workspace-reuse", "fork-chat-scratch"],
		});

		await waitFor(() =>
			expect(activeChats).toHaveBeenCalledWith(
				workspaceId,
				chatId,
				expect.anything(),
			),
		);
	});

	it("never approves when the shared workspace warning is dismissed", async () => {
		const { decide, user } = setup({
			experiments: ["fork-workspace-reuse", "fork-chat-scratch"],
			otherActiveChats: true,
		});

		await user.click(
			await screen.findByRole("button", {
				name: "Dismiss shared workspace warning",
			}),
		);
		expect(decide).not.toHaveBeenCalled();

		await user.click(screen.getByRole("button", { name: "Attach alice/dev" }));
		await waitFor(() => expect(decide).toHaveBeenCalledTimes(1));
		expect(decide).toHaveBeenCalledWith(chatId, {
			tool_call_id: toolCallId,
			workspace_id: workspaceId,
			approve: true,
		});
	});

	it("never approves on Don't show again", async () => {
		const { decide, user } = setup({
			experiments: ["fork-workspace-reuse", "fork-chat-scratch"],
			otherActiveChats: true,
		});

		await user.click(
			await screen.findByRole("button", { name: "Don't show again" }),
		);
		expect(localStorage.getItem(forkSharedWorkspaceWarningStorageKey)).toBe(
			"true",
		);
		expect(decide).not.toHaveBeenCalled();

		await user.click(screen.getByRole("button", { name: "Attach alice/dev" }));
		await waitFor(() => expect(decide).toHaveBeenCalledTimes(1));
	});
});
