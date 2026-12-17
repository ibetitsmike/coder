import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { type QueryClient, QueryClientProvider } from "react-query";
import { createMemoryRouter, RouterProvider } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import * as forkChatScratchApi from "#/api/forkChatScratch";
import * as forkWorkspaceReuseApi from "#/api/forkWorkspaceReuse";
import { chatEntityKey } from "#/api/queries/chats";
import type {
	Experiment,
	ForkChatWorkspaceAttachmentRequest,
} from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { MockChat } from "#/testHelpers/chatEntities";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
	MockUserMember,
	MockUserOwner,
	mockApiError,
} from "#/testHelpers/entities";
import { seedChatWriteAccess } from "#/testHelpers/forkWorkflows";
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

const chatId = "11111111-1111-4111-8111-111111111111";
const toolCallId = "call-attach-1";
const workspaceId = "22222222-2222-4222-8222-222222222222";

const pendingResult = {
	status: "pending",
	async: true,
	confirmation_required: true,
	workspace: {
		id: workspaceId,
		name: "dev",
		owner_username: "alice",
		template_name: "docker",
		status: "running",
	},
	next_step: "Wait for the user.",
};

const row = (
	overrides: Partial<ForkChatWorkspaceAttachmentRequest> = {},
): ForkChatWorkspaceAttachmentRequest => ({
	tool_call_id: toolCallId,
	organization_id: MockChat.organization_id,
	workspace_id: workspaceId,
	workspace_owner_username: "alice",
	workspace_name: "dev",
	template_name: "docker",
	confirmation_required: true,
	status: "pending",
	created_at: "2024-01-01T00:00:00Z",
	...overrides,
});

type SetupOptions = {
	experiments?: Experiment[];
	rows?: ForkChatWorkspaceAttachmentRequest[];
	chatStatus?: typeof MockChat.status;
	viewer?: typeof MockUserOwner;
	otherActiveChats?: boolean;
};

const setup = ({
	experiments = ["fork-workspace-reuse"],
	rows = [row()],
	chatStatus = "waiting",
	viewer = MockUserOwner,
	otherActiveChats = false,
}: SetupOptions = {}) => {
	auth.user = viewer;
	const queryClient: QueryClient = createTestQueryClient();
	seedChatWriteAccess(queryClient, chatId, true);
	queryClient.setQueryData(chatEntityKey(chatId), {
		...MockChat,
		id: chatId,
		status: chatStatus,
	});
	const list = vi
		.spyOn(forkWorkspaceReuseApi, "getChatWorkspaceAttachments")
		.mockResolvedValue(rows);
	const decide = vi
		.spyOn(forkWorkspaceReuseApi, "decideChatWorkspaceAttachment")
		.mockImplementation(async (_chatId, req) =>
			row({ status: req.approve ? "attached" : "denied" }),
		);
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
						result={JSON.stringify(pendingResult)}
						isError={false}
						organizationId={MockChat.organization_id}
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
	return { list, decide, activeChats, user: userEvent.setup() };
};

beforeEach(() => {
	localStorage.clear();
});

afterEach(() => {
	vi.restoreAllMocks();
	localStorage.clear();
});

describe("ForkWorkspaceAttachmentTool", () => {
	it("approves the stored request's workspace", async () => {
		const { decide, user } = setup();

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
	});

	it("declines", async () => {
		const { decide, user } = setup();

		await user.click(await screen.findByRole("button", { name: "Decline" }));

		await waitFor(() =>
			expect(decide).toHaveBeenCalledWith(chatId, {
				tool_call_id: toolCallId,
				workspace_id: workspaceId,
				approve: false,
			}),
		);
	});

	it("does not answer while the chat runs", async () => {
		const { decide, user } = setup({ chatStatus: "running" });

		const approve = await screen.findByRole("button", {
			name: "Attach alice/dev",
		});
		expect(approve).toBeDisabled();
		await user.click(approve);
		await user.click(screen.getByRole("button", { name: "Decline" }));
		expect(decide).not.toHaveBeenCalled();
	});

	it("offers no answer to a viewer who does not own the chat", async () => {
		const { list, decide } = setup({ viewer: MockUserMember });

		await screen.findByText("Only the chat owner can answer this request.");
		expect(list).toHaveBeenCalled();
		expect(
			screen.queryByRole("button", { name: "Attach alice/dev" }),
		).not.toBeInTheDocument();
		expect(decide).not.toHaveBeenCalled();
	});

	it("treats the stored request as authoritative over a pending result", async () => {
		const { decide } = setup({ rows: [row({ status: "denied" })] });

		await screen.findByText("The chat keeps its current workspace.");
		expect(
			screen.queryByRole("button", { name: "Attach alice/dev" }),
		).not.toBeInTheDocument();
		expect(decide).not.toHaveBeenCalled();
	});

	it("offers no answer until the request is stored", async () => {
		const { list, decide } = setup({ rows: [] });

		await waitFor(() => expect(list).toHaveBeenCalled());
		await screen.findByText("alice/dev");
		expect(
			screen.queryByRole("button", { name: "Attach alice/dev" }),
		).not.toBeInTheDocument();
		expect(decide).not.toHaveBeenCalled();
	});

	it("shows why an answer was refused", async () => {
		const { decide, user } = setup();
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

		expect(await screen.findByRole("alert")).toHaveTextContent(
			"This attachment request was already answered or was replaced.",
		);
	});

	it("falls back while fork-workspace-reuse is off", async () => {
		const { list } = setup({ experiments: [] });

		await new Promise((resolve) => setTimeout(resolve, 0));
		expect(list).not.toHaveBeenCalled();
		expect(
			screen.queryByRole("button", { name: "Attach alice/dev" }),
		).not.toBeInTheDocument();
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
		expect(
			screen.getByRole("button", { name: "Attach alice/dev" }),
		).toBeEnabled();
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
		expect(
			screen.getByRole("button", { name: "Attach alice/dev" }),
		).toBeEnabled();
	});
});
