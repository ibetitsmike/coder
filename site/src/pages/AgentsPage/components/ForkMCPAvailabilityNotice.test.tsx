import { act, render, screen, waitFor } from "@testing-library/react";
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

const mockJira: TypesGen.MCPServerConfig = {
	...MockMCPServerConfig,
	id: "mcp-jira",
	display_name: "Jira",
	availability: "default_on",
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
	forkSkipMCPServerIds?: readonly string[];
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
			onSend={(text, busyBehavior, forkSkipMCPServerIds) =>
				onSend({
					text,
					busyBehavior,
					mcpServerIds: selected,
					forkSkipMCPServerIds,
				})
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

const lastSkip = (onSend: ReturnType<typeof vi.fn<(call: SendCall) => void>>) =>
	onSend.mock.lastCall?.[0].forkSkipMCPServerIds;

const connectPath = (server: TypesGen.MCPServerConfig) =>
	`/api/v2/organizations/${organizationId}/mcp-servers/${server.id}/oauth2/connect`;

// Stands in for the OAuth popup: the completion message must come from
// the window that window.open returned.
const mockPopup = () => {
	const iframe = document.createElement("iframe");
	document.body.appendChild(iframe);
	const popup = iframe.contentWindow;
	if (!popup) {
		throw new Error("iframe contentWindow unavailable");
	}
	const open = vi.spyOn(window, "open").mockReturnValue(popup);
	return { popup, open };
};

const postSignInComplete = (popup: Window, server: TypesGen.MCPServerConfig) =>
	act(() => {
		window.dispatchEvent(
			new MessageEvent("message", {
				data: { type: "mcp-oauth2-complete", serverID: server.id },
				origin: location.origin,
				source: popup,
			}),
		);
	});

const waitForServers = (
	queryClient: ReturnType<typeof createTestQueryClient>,
	servers: TypesGen.MCPServerConfig[],
) =>
	waitFor(() =>
		expect(
			queryClient.getQueryData(mcpServerConfigs(organizationId).queryKey),
		).toEqual(servers),
	);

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
			forkSkipMCPServerIds: [mockGitHub.id],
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
			forkSkipMCPServerIds: [mockGitHub.id],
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
		expect(lastSkip(onSend)).toBeUndefined();
	});

	it("still tries a server the administrator requires in a held send", async () => {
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
		expect(screen.getByRole("alert")).toHaveTextContent(
			"Your administrator requires Sentry, so this message still tries it.",
		);
		expect(
			screen.queryByRole("button", { name: "Send without it" }),
		).not.toBeInTheDocument();
		await user.click(screen.getByRole("button", { name: "Send anyway" }));
		expect(onSend).toHaveBeenLastCalledWith({
			text: "Check new errors",
			busyBehavior: undefined,
			mcpServerIds: [mockSentry.id],
		});
		expect(lastSkip(onSend)).toBeUndefined();
	});

	it("skips only the optional server when a required one is also signed out", async () => {
		const user = userEvent.setup();
		const { onSend } = renderComposer({
			servers: [mockSentry, mockGitHub],
			initialSelected: [mockSentry.id, mockGitHub.id],
		});

		await typeAndSend(user, "Check new errors");
		expect(screen.getByRole("alert")).toHaveTextContent(
			"Send this message without GitHub? It stays selected for later messages. Your administrator requires Sentry, so this message still tries it.",
		);
		await user.click(screen.getByRole("button", { name: "Send without it" }));
		expect(onSend).toHaveBeenLastCalledWith({
			text: "Check new errors",
			busyBehavior: undefined,
			mcpServerIds: [mockSentry.id, mockGitHub.id],
			forkSkipMCPServerIds: [mockGitHub.id],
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
			forkSkipMCPServerIds: [mockGitHub.id],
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

	it("drops a held send after a reconnect and asks again after a sign-out", async () => {
		const user = userEvent.setup();
		const { onSend, getServers, queryClient } = renderComposer({
			servers: [mockGitHub],
			initialSelected: [mockGitHub.id],
		});
		const { popup, open } = mockPopup();
		const connected = { ...mockGitHub, auth_connected: true };

		await typeAndSend(user, "Summarize my open PRs");
		expect(onSend).not.toHaveBeenCalled();

		await user.click(screen.getByRole("button", { name: "Reconnect GitHub" }));
		expect(open).toHaveBeenCalledWith(
			connectPath(mockGitHub),
			"_blank",
			"width=900,height=600",
		);
		getServers.mockResolvedValue([connected]);
		postSignInComplete(popup, mockGitHub);
		await waitForServers(queryClient, [connected]);

		// Signing in does not send the held message by itself; the next
		// send goes out without asking.
		expect(onSend).not.toHaveBeenCalled();
		await user.click(screen.getByRole("button", { name: "Send" }));
		expect(onSend).toHaveBeenCalledTimes(1);
		expect(onSend).toHaveBeenLastCalledWith({
			text: "Summarize my open PRs",
			busyBehavior: undefined,
			mcpServerIds: [mockGitHub.id],
		});
		expect(lastSkip(onSend)).toBeUndefined();

		// The sign-in expires while the user writes the next message. The
		// old held send must not come back: if it did, its prompt would take
		// focus and the Enter below would cancel instead of send.
		await user.click(screen.getByRole("textbox", { name: "Chat message" }));
		getServers.mockResolvedValue([mockGitHub]);
		await act(() => queryClient.invalidateQueries());
		await waitForServers(queryClient, [mockGitHub]);
		await user.keyboard(" again{Enter}");
		expect(onSend).toHaveBeenCalledTimes(1);
		await user.click(screen.getByRole("button", { name: "Send without it" }));
		expect(onSend).toHaveBeenCalledTimes(2);
		expect(onSend).toHaveBeenLastCalledWith({
			text: "Summarize my open PRs again",
			busyBehavior: undefined,
			mcpServerIds: [mockGitHub.id],
			forkSkipMCPServerIds: [mockGitHub.id],
		});
	});

	it("runs one reconnect at a time across servers", async () => {
		const user = userEvent.setup();
		const { getServers, queryClient } = renderComposer({
			servers: [mockGitHub, mockJira],
			initialSelected: [mockGitHub.id, mockJira.id],
		});
		const { popup, open } = mockPopup();
		const close = vi.spyOn(popup, "close");

		await user.click(screen.getByRole("button", { name: "Reconnect GitHub" }));
		await user.click(screen.getByRole("button", { name: "Reconnect Jira" }));
		expect(open).toHaveBeenCalledTimes(1);
		expect(open).toHaveBeenLastCalledWith(
			connectPath(mockGitHub),
			"_blank",
			"width=900,height=600",
		);
		expect(close).not.toHaveBeenCalled();

		const githubConnected = [{ ...mockGitHub, auth_connected: true }, mockJira];
		getServers.mockResolvedValue(githubConnected);
		postSignInComplete(popup, mockGitHub);
		await waitForServers(queryClient, githubConnected);

		await user.click(screen.getByRole("button", { name: "Reconnect Jira" }));
		expect(open).toHaveBeenCalledTimes(2);
		expect(open).toHaveBeenLastCalledWith(
			connectPath(mockJira),
			"_blank",
			"width=900,height=600",
		);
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
		expect(lastSkip(onSend)).toBeUndefined();
	});
});
