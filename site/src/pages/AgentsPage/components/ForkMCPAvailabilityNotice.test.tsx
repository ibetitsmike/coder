import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { useQuery } from "react-query";
import { MemoryRouter } from "react-router";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { AppProviders } from "#/AppProviders";
import { API } from "#/api/api";
import { mcpServerConfigs, mcpServerConfigsKey } from "#/api/queries/chats";
import type * as TypesGen from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { MockMCPServerConfig } from "#/testHelpers/chatEntities";
import { MockPersonalModelOptions } from "#/testHelpers/chatModels";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import { createTestQueryClient } from "#/testHelpers/renderHelpers";
import { AgentChatInput } from "./AgentChatInput";
import { forkSignedOutMCPServers } from "./ForkMCPAvailabilityNotice";

const organizationId = "org-1";
const serversKey = mcpServerConfigsKey(organizationId);

const mockGitHub: TypesGen.MCPServerConfig = {
	...MockMCPServerConfig,
	id: "mcp-github",
	display_name: "GitHub",
	auth_type: "oauth2",
	auth_connected: false,
};

const mockJira: TypesGen.MCPServerConfig = {
	...mockGitHub,
	id: "mcp-jira",
	display_name: "Jira",
};

const mockSentryRequired: TypesGen.MCPServerConfig = {
	...mockGitHub,
	id: "mcp-sentry",
	display_name: "Sentry",
	availability: "force_on",
};

type HarnessProps = {
	isDisabled: boolean;
	onSelectionChange: (ids: string[]) => void;
};

// Mirrors AgentChatPage: the server list comes from the MCP config query and
// the selection lives in state that the composer changes.
const Harness: React.FC<HarnessProps> = ({ isDisabled, onSelectionChange }) => {
	const serversQuery = useQuery(mcpServerConfigs(organizationId));
	const [selected, setSelected] = useState(
		() => serversQuery.data?.map((server) => server.id) ?? [],
	);
	return (
		<AgentChatInput
			onSend={vi.fn()}
			initialValue=""
			onContentChange={vi.fn()}
			planModeEnabled={false}
			onPlanModeToggle={vi.fn()}
			isDisabled={isDisabled}
			isLoading={false}
			selectedModel={MockPersonalModelOptions[0].id}
			onModelChange={vi.fn()}
			modelOptions={MockPersonalModelOptions}
			modelSelectorPlaceholder="Select model"
			hasModelOptions
			canConfigureAgentSetup={false}
			isModelCatalogLoading={false}
			chatOrganizationId={organizationId}
			mcpServers={serversQuery.data ?? []}
			selectedMCPServerIds={selected}
			onMCPSelectionChange={(ids) => {
				setSelected(ids);
				onSelectionChange(ids);
			}}
		/>
	);
};

const renderComposer = ({
	servers,
	isDisabled = false,
	experiments = ["fork-mcp-availability"],
}: {
	servers: TypesGen.MCPServerConfig[];
	isDisabled?: boolean;
	experiments?: TypesGen.Experiment[];
}) => {
	const getServers = vi
		.spyOn(API.experimental, "getMCPServerConfigs")
		.mockResolvedValue(servers);
	const onSelectionChange = vi.fn<(ids: string[]) => void>();
	const queryClient = createTestQueryClient();
	queryClient.setQueryData(serversKey, servers);
	render(
		<AppProviders queryClient={queryClient}>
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
				<Harness
					isDisabled={isDisabled}
					onSelectionChange={onSelectionChange}
				/>
			</DashboardContext.Provider>
		</AppProviders>,
		{ wrapper: MemoryRouter },
	);
	return { onSelectionChange, getServers, queryClient };
};

const editor = () => screen.getByRole("textbox", { name: "Chat message" });

const connectPath = (server: TypesGen.MCPServerConfig) =>
	`/api/v2/organizations/${organizationId}/mcp-servers/${server.id}/oauth2/connect`;

// Stands in for the OAuth popup: the completion message must come from the
// window that window.open returned.
const mockPopup = () => {
	const iframe = document.createElement("iframe");
	document.body.append(iframe);
	const popup = iframe.contentWindow;
	if (!popup) {
		throw new Error("iframe contentWindow unavailable");
	}
	return { popup, open: vi.spyOn(window, "open").mockReturnValue(popup) };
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

// jsdom has no layout, and Lexical measures the selection when it focuses.
beforeAll(() => {
	Range.prototype.getBoundingClientRect = () => new DOMRect(0, 0, 1, 16);
});

afterEach(() => {
	vi.restoreAllMocks();
	document.body.replaceChildren();
});

describe("forkSignedOutMCPServers", () => {
	it("lists selected and required servers that need a sign-in", () => {
		const apiKey: TypesGen.MCPServerConfig = {
			...mockGitHub,
			id: "api-key",
			auth_type: "api_key",
		};
		const connected = { ...mockGitHub, id: "connected", auth_connected: true };
		expect(
			forkSignedOutMCPServers(
				[mockGitHub, mockJira, mockSentryRequired, apiKey, connected],
				[mockGitHub.id, apiKey.id, connected.id],
			),
		).toEqual([
			{ server: mockGitHub, isRequired: false },
			{ server: mockSentryRequired, isRequired: true },
		]);
	});
});

describe("ForkMCPAvailabilityNotice", () => {
	it("removes one server from the chat and keeps the others", async () => {
		const user = userEvent.setup();
		const { onSelectionChange } = renderComposer({
			servers: [mockGitHub, mockJira],
		});

		await user.click(
			screen.getByRole("button", { name: "Remove GitHub from this chat" }),
		);
		await waitFor(() => expect(editor()).toHaveFocus());
		expect(onSelectionChange).toHaveBeenCalledExactlyOnceWith([mockJira.id]);
	});

	it("does not change the selection of a disabled composer", async () => {
		const user = userEvent.setup();
		const { onSelectionChange } = renderComposer({
			servers: [mockGitHub],
			isDisabled: true,
		});

		await user.click(
			screen.getByRole("button", { name: "Remove GitHub from this chat" }),
		);
		expect(onSelectionChange).not.toHaveBeenCalled();
	});

	it("reconnects one server at a time and refetches the servers", async () => {
		const user = userEvent.setup();
		const { getServers, queryClient } = renderComposer({
			servers: [mockGitHub, mockJira],
		});
		const { popup, open } = mockPopup();

		await user.click(screen.getByRole("button", { name: "Reconnect GitHub" }));
		await user.click(screen.getByRole("button", { name: "Reconnect Jira" }));
		expect(open.mock.calls.map(([url]) => url)).toEqual([
			connectPath(mockGitHub),
		]);

		const githubConnected = [{ ...mockGitHub, auth_connected: true }, mockJira];
		getServers.mockResolvedValue(githubConnected);
		postSignInComplete(popup, mockGitHub);
		await waitFor(() => expect(editor()).toHaveFocus());
		await waitFor(() =>
			expect(queryClient.getQueryData(serversKey)).toEqual(githubConnected),
		);

		await user.click(screen.getByRole("button", { name: "Reconnect Jira" }));
		expect(open.mock.lastCall?.[0]).toBe(connectPath(mockJira));
	});

	it("ignores sign-in messages while fork-mcp-availability is off", async () => {
		const { getServers, queryClient } = renderComposer({
			servers: [mockGitHub],
			experiments: [],
		});
		const { popup } = mockPopup();
		await waitFor(() => expect(queryClient.isFetching()).toBe(0));
		getServers.mockClear();

		postSignInComplete(popup, mockGitHub);
		expect(queryClient.isFetching()).toBe(0);
		expect(getServers).not.toHaveBeenCalled();
	});
});
