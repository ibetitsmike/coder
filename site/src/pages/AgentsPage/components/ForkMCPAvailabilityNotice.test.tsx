import {
	act,
	render,
	renderHook,
	screen,
	waitFor,
} from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { useQuery } from "react-query";
import { MemoryRouter } from "react-router";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { AppProviders } from "#/AppProviders";
import { API } from "#/api/api";
import { mcpServerConfigs } from "#/api/queries/chats";
import type * as TypesGen from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { MockMCPServerConfig } from "#/testHelpers/chatEntities";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import { createTestQueryClient } from "#/testHelpers/renderHelpers";
import { AgentChatInput } from "./AgentChatInput";
import { useForkMCPSendHold } from "./ForkMCPAvailabilityNotice";

const organizationId = "org-1";

const modelOptions = [
	{
		id: "model-config-1",
		provider: "openai",
		model: "gpt-4o",
		displayName: "GPT-4o",
	},
] as const;

const mockGitHub: TypesGen.MCPServerConfig = {
	...MockMCPServerConfig,
	id: "mcp-github",
	display_name: "GitHub",
	availability: "default_on",
	auth_type: "oauth2",
	auth_connected: false,
};

const mockSentry: TypesGen.MCPServerConfig = {
	...MockMCPServerConfig,
	id: "mcp-sentry",
	display_name: "Sentry",
	availability: "force_on",
	auth_type: "oauth2",
	auth_connected: false,
};

const mockLinear: TypesGen.MCPServerConfig = {
	...MockMCPServerConfig,
	id: "mcp-linear",
	display_name: "Linear",
	availability: "default_on",
	auth_type: "api_key",
};

type SendCall = {
	text: string;
	busyBehavior?: TypesGen.ChatBusyBehavior;
	mcpServerIds: readonly string[];
};

type HarnessProps = {
	initialSelected: string[];
	isStreaming?: boolean;
	onSend: (call: SendCall) => void;
};

// Mirrors AgentChatPage: the server list comes from the MCP config query and
// the selection lives in state the composer changes.
const Harness: React.FC<HarnessProps> = ({
	initialSelected,
	isStreaming,
	onSend,
}) => {
	const serversQuery = useQuery(mcpServerConfigs(organizationId));
	const [selected, setSelected] = useState(initialSelected);
	return (
		<AgentChatInput
			onSend={(text, busyBehavior) =>
				onSend({ text, busyBehavior, mcpServerIds: selected })
			}
			isDisabled={false}
			isLoading={false}
			isStreaming={isStreaming}
			onInterrupt={isStreaming ? vi.fn() : undefined}
			selectedModel={modelOptions[0].id}
			onModelChange={vi.fn()}
			modelOptions={modelOptions}
			modelSelectorPlaceholder="Select model"
			hasModelOptions
			canConfigureAgentSetup={false}
			initialValue=""
			onContentChange={vi.fn()}
			planModeEnabled={false}
			onPlanModeToggle={vi.fn()}
			isModelCatalogLoading={false}
			chatOrganizationId={organizationId}
			mcpServers={serversQuery.data ?? []}
			selectedMCPServerIds={selected}
			onMCPSelectionChange={setSelected}
		/>
	);
};

const renderComposer = ({
	servers,
	experiments = ["fork-mcp-availability"],
	...props
}: Omit<HarnessProps, "onSend"> & {
	servers: TypesGen.MCPServerConfig[];
	experiments?: TypesGen.Experiment[];
}) => {
	const getServers = vi
		.spyOn(API.experimental, "getMCPServerConfigs")
		.mockResolvedValue(servers);
	const onSend = vi.fn<(call: SendCall) => void>();
	const queryClient = createTestQueryClient();
	queryClient.setQueryData(mcpServerConfigs(organizationId).queryKey, servers);
	render(
		<AppProviders queryClient={queryClient}>
			<DashboardContext.Provider value={dashboardValue(experiments)}>
				<Harness {...props} onSend={onSend} />
			</DashboardContext.Provider>
		</AppProviders>,
		{ wrapper: MemoryRouter },
	);
	return { onSend, getServers, queryClient };
};

const typeAndSend = async (
	user: ReturnType<typeof userEvent.setup>,
	text: string,
) => {
	await user.click(screen.getByRole("textbox", { name: "Chat message" }));
	await user.paste(text);
	await user.click(screen.getByRole("button", { name: "Send" }));
};

const dashboardValue = (experiments: TypesGen.Experiment[]) => ({
	entitlements: MockEntitlements,
	experiments,
	appearance: MockAppearanceConfig,
	buildInfo: MockBuildInfo,
	organizations: [MockDefaultOrganization],
	showOrganizations: false,
	canViewOrganizationSettings: false,
});

beforeAll(() => {
	Object.defineProperty(Range.prototype, "getBoundingClientRect", {
		configurable: true,
		value: () => new DOMRect(0, 0, 1, 16),
	});
});

afterEach(() => {
	vi.restoreAllMocks();
	for (const iframe of document.querySelectorAll("iframe")) {
		iframe.remove();
	}
});

describe("ForkMCPAvailabilityNotice", () => {
	it("sends once without a signed-out server and keeps it selected", async () => {
		const user = userEvent.setup();
		const { onSend } = renderComposer({
			servers: [mockGitHub, mockLinear],
			initialSelected: [mockGitHub.id, mockLinear.id],
		});

		await typeAndSend(user, "Summarize my open PRs");
		expect(onSend).not.toHaveBeenCalled();

		await user.click(screen.getByRole("button", { name: "Send without it" }));
		expect(onSend).toHaveBeenCalledTimes(1);
		expect(onSend).toHaveBeenLastCalledWith({
			text: "Summarize my open PRs",
			busyBehavior: undefined,
			mcpServerIds: [mockGitHub.id, mockLinear.id],
		});

		// The choice covers one message: the next send asks again. The harness
		// does not clear the draft, so the same text goes out.
		await user.click(screen.getByRole("button", { name: "Send" }));
		expect(onSend).toHaveBeenCalledTimes(1);
		await user.click(screen.getByRole("button", { name: "Send without it" }));
		expect(onSend).toHaveBeenCalledTimes(2);
		expect(onSend).toHaveBeenLastCalledWith({
			text: "Summarize my open PRs",
			busyBehavior: undefined,
			mcpServerIds: [mockGitHub.id, mockLinear.id],
		});
	});

	it("sends after the user removes the server from the chat", async () => {
		const user = userEvent.setup();
		const { onSend } = renderComposer({
			servers: [mockGitHub, mockLinear],
			initialSelected: [mockGitHub.id, mockLinear.id],
		});

		await typeAndSend(user, "Summarize my open PRs");
		await user.click(
			screen.getByRole("button", { name: "Remove GitHub from this chat" }),
		);
		expect(onSend).not.toHaveBeenCalled();

		await user.click(screen.getByRole("button", { name: "Send" }));
		expect(onSend).toHaveBeenLastCalledWith({
			text: "Summarize my open PRs",
			busyBehavior: undefined,
			mcpServerIds: [mockLinear.id],
		});
	});

	it("keeps a server the administrator requires in a held send", async () => {
		const user = userEvent.setup();
		const { onSend } = renderComposer({
			servers: [mockSentry, mockGitHub],
			initialSelected: [mockSentry.id, mockGitHub.id],
		});

		await user.click(
			screen.getByRole("button", { name: "Remove GitHub from this chat" }),
		);
		await typeAndSend(user, "Check new errors");
		expect(onSend).not.toHaveBeenCalled();
		await user.click(screen.getByRole("button", { name: "Send without it" }));
		expect(onSend).toHaveBeenLastCalledWith({
			text: "Check new errors",
			busyBehavior: undefined,
			mcpServerIds: [mockSentry.id],
		});
	});

	it("keeps the queue choice of a held send", async () => {
		const user = userEvent.setup();
		const { onSend } = renderComposer({
			servers: [mockGitHub],
			initialSelected: [mockGitHub.id],
			isStreaming: true,
		});

		await user.click(screen.getByRole("textbox", { name: "Chat message" }));
		await user.paste("Run the tests after this");
		await user.keyboard("{Control>}{Enter}{/Control}");
		expect(onSend).not.toHaveBeenCalled();
		await user.click(screen.getByRole("button", { name: "Send without it" }));
		expect(onSend).toHaveBeenLastCalledWith({
			text: "Run the tests after this",
			busyBehavior: "queue",
			mcpServerIds: [mockGitHub.id],
		});
	});

	it("cancels a held send and keeps the draft", async () => {
		const user = userEvent.setup();
		const { onSend } = renderComposer({
			servers: [mockGitHub],
			initialSelected: [mockGitHub.id],
		});

		await typeAndSend(user, "Summarize my open PRs");
		await user.click(screen.getByRole("button", { name: "Cancel" }));
		expect(onSend).not.toHaveBeenCalled();
		const editor = screen.getByRole("textbox", { name: "Chat message" });
		expect(editor.textContent).toBe("Summarize my open PRs");
		expect(editor).toHaveFocus();
	});

	it("stops holding sends after a reconnect", async () => {
		const user = userEvent.setup();
		const { onSend, getServers, queryClient } = renderComposer({
			servers: [mockGitHub],
			initialSelected: [mockGitHub.id],
		});
		const iframe = document.createElement("iframe");
		document.body.appendChild(iframe);
		const popup = iframe.contentWindow;
		if (!popup) {
			throw new Error("iframe contentWindow unavailable");
		}
		const open = vi.spyOn(window, "open").mockReturnValue(popup);

		await user.click(screen.getByRole("button", { name: "Reconnect GitHub" }));
		expect(open).toHaveBeenCalledWith(
			`/api/v2/organizations/${organizationId}/mcp-servers/${mockGitHub.id}/oauth2/connect`,
			"_blank",
			"width=900,height=600",
		);

		getServers.mockResolvedValue([{ ...mockGitHub, auth_connected: true }]);
		act(() => {
			window.dispatchEvent(
				new MessageEvent("message", {
					data: { type: "mcp-oauth2-complete", serverID: mockGitHub.id },
					origin: location.origin,
					source: popup,
				}),
			);
		});
		await waitFor(() =>
			expect(
				queryClient.getQueryData(mcpServerConfigs(organizationId).queryKey),
			).toEqual([{ ...mockGitHub, auth_connected: true }]),
		);

		await typeAndSend(user, "Summarize my open PRs");
		expect(onSend).toHaveBeenLastCalledWith({
			text: "Summarize my open PRs",
			busyBehavior: undefined,
			mcpServerIds: [mockGitHub.id],
		});
	});

	it("changes nothing while fork-mcp-availability is off", async () => {
		const user = userEvent.setup();
		const { onSend } = renderComposer({
			servers: [mockGitHub],
			initialSelected: [mockGitHub.id],
			experiments: [],
		});

		await typeAndSend(user, "Summarize my open PRs");
		expect(onSend).toHaveBeenLastCalledWith({
			text: "Summarize my open PRs",
			busyBehavior: undefined,
			mcpServerIds: [mockGitHub.id],
		});
	});

	it("drops a held send once the server signs in again", () => {
		const { result, rerender } = renderHook(
			({ servers }) => useForkMCPSendHold(servers, [mockGitHub.id]),
			{
				initialProps: { servers: [mockGitHub] },
				wrapper: ({ children }) => (
					<DashboardContext.Provider
						value={dashboardValue(["fork-mcp-availability"])}
					>
						{children}
					</DashboardContext.Provider>
				),
			},
		);

		act(() => {
			expect(result.current.hold("queue")).toBe(true);
		});
		expect(result.current.pending).toEqual({ busyBehavior: "queue" });

		rerender({ servers: [{ ...mockGitHub, auth_connected: true }] });
		expect(result.current.pending).toBe(null);

		// A later sign-out must not bring back the old prompt.
		rerender({ servers: [mockGitHub] });
		expect(result.current.pending).toBe(null);
	});
});
