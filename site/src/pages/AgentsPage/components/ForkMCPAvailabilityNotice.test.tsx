import {
	act,
	fireEvent,
	render,
	screen,
	waitFor,
	waitForElementToBeRemoved,
} from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { useQuery } from "react-query";
import { MemoryRouter } from "react-router";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { AppProviders } from "#/AppProviders";
import { API } from "#/api/api";
import { mcpServerConfigs, mcpServerConfigsKey } from "#/api/queries/chats";
import { organizationSkillsKey } from "#/api/queries/organizationSkills";
import { userSkillsKey } from "#/api/queries/userSkills";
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
import { MockSkill } from "#/testHelpers/skills";
import fixtures from "../utils/forkSecretFixtures.json";
import { CHAT_SLASH_COMMANDS } from "../utils/slashCommands";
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

const mockFile = new File(["logs"], "logs.txt", { type: "text/plain" });
const uploadStates = new Map([
	[mockFile, { status: "uploaded", fileId: "file-1" } as const],
]);

type HarnessProps = Pick<
	React.ComponentProps<typeof AgentChatInput>,
	"attachments" | "isDisabled" | "onInterrupt" | "onSend"
> & {
	initialSelected: readonly string[];
	onSelectionChange: (ids: string[]) => void;
};

// Mirrors AgentChatPage: the server list comes from the MCP config query and
// the selection lives in state that the composer changes.
const Harness: React.FC<HarnessProps> = ({
	initialSelected,
	onSelectionChange,
	...props
}) => {
	const serversQuery = useQuery(mcpServerConfigs(organizationId));
	const [selected, setSelected] = useState(initialSelected);
	return (
		<AgentChatInput
			{...props}
			isStreaming
			uploadStates={uploadStates}
			slashCommands={CHAT_SLASH_COMMANDS}
			initialValue=""
			onContentChange={vi.fn()}
			planModeEnabled={false}
			onPlanModeToggle={vi.fn()}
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
	selected = servers.map((server) => server.id),
	isListCached = true,
	retry = 0,
	isDisabled = false,
	attachments,
	skills = [],
	experiments = ["fork-mcp-availability"],
}: {
	servers: TypesGen.MCPServerConfig[];
	selected?: readonly string[];
	isListCached?: boolean;
	/** Retries of a failed server list load, one minute apart. */
	retry?: number;
	isDisabled?: boolean;
	attachments?: File[];
	/** The user's skills, or null while they are not loaded. */
	skills?: TypesGen.SkillMetadata[] | null;
	experiments?: TypesGen.Experiment[];
}) => {
	const getServers = vi
		.spyOn(API.experimental, "getMCPServerConfigs")
		.mockResolvedValue(servers);
	const onSelectionChange = vi.fn<(ids: string[]) => void>();
	const onSend = vi.fn();
	const onInterrupt = vi.fn();
	const queryClient = createTestQueryClient();
	queryClient.setQueryDefaults(serversKey, { retry, retryDelay: 60_000 });
	if (isListCached) {
		queryClient.setQueryData(serversKey, servers);
	}
	queryClient.setQueryData(organizationSkillsKey(organizationId), []);
	if (skills) {
		queryClient.setQueryData(userSkillsKey(), skills);
	}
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
					initialSelected={selected}
					isDisabled={isDisabled}
					attachments={attachments}
					onInterrupt={onInterrupt}
					onSend={onSend}
					onSelectionChange={onSelectionChange}
				/>
			</DashboardContext.Provider>
		</AppProviders>,
		{ wrapper: MemoryRouter },
	);
	return {
		user: userEvent.setup(),
		onSelectionChange,
		onSend,
		onInterrupt,
		getServers,
		queryClient,
	};
};

const editor = () => screen.getByRole("textbox", { name: "Chat message" });

const pasteAndSend = async (
	user: ReturnType<typeof userEvent.setup>,
	text: string,
	keys = "{Enter}",
) => {
	await user.click(editor());
	await user.paste(text);
	await user.keyboard(keys);
};

const answer = (name: string) => screen.getByRole("button", { name });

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
	it("removes one server from the selection and keeps the others", async () => {
		const user = userEvent.setup();
		const { onSelectionChange } = renderComposer({
			servers: [mockGitHub, mockJira],
		});

		await user.click(screen.getByRole("button", { name: "Remove GitHub" }));
		await waitFor(() => expect(editor()).toHaveFocus());
		expect(onSelectionChange).toHaveBeenCalledExactlyOnceWith([mockJira.id]);
	});

	it("reconnects a required server and does not offer to remove it", async () => {
		const { user, onSelectionChange } = renderComposer({
			servers: [mockSentryRequired, mockGitHub],
		});
		const { open } = mockPopup();

		await user.click(screen.getByRole("button", { name: "Reconnect Sentry" }));
		expect(open.mock.lastCall?.[0]).toBe(connectPath(mockSentryRequired));
		for (const remove of screen.getAllByRole("button", { name: /^Remove/ })) {
			await user.click(remove);
		}
		expect(onSelectionChange.mock.calls).toEqual([[[mockSentryRequired.id]]]);
	});

	it("does not change the selection of a disabled composer", async () => {
		const user = userEvent.setup();
		const { onSelectionChange } = renderComposer({
			servers: [mockGitHub],
			isDisabled: true,
		});

		await user.click(screen.getByRole("button", { name: "Remove GitHub" }));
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

describe("ForkMCPSendHoldPrompt", () => {
	it("skips only the optional server, for one message", async () => {
		const { user, onSend } = renderComposer({
			servers: [mockGitHub, mockSentryRequired],
		});

		await pasteAndSend(user, "hello");
		expect(onSend).not.toHaveBeenCalled();
		await user.click(answer("Send without it"));
		expect(onSend.mock.calls).toEqual([["hello", undefined, [mockGitHub.id]]]);

		await user.click(editor());
		await user.keyboard("{Enter}");
		expect(onSend).toHaveBeenCalledTimes(1);
	});

	it("sends without a skip list when only a required server is signed out", async () => {
		const { user, onSend } = renderComposer({ servers: [mockSentryRequired] });

		await pasteAndSend(user, "hello");
		expect(onSend).not.toHaveBeenCalled();
		await user.click(answer("Send anyway"));
		expect(onSend.mock.calls).toEqual([["hello", undefined]]);
	});

	it("keeps the queue choice of a held send", async () => {
		const { user, onSend } = renderComposer({ servers: [mockGitHub] });

		await pasteAndSend(user, "hello", "{Control>}{Enter}{/Control}");
		await user.click(answer("Send without it"));
		expect(onSend.mock.calls).toEqual([["hello", "queue", [mockGitHub.id]]]);
	});

	it.each(["{Enter}", "{Escape}"])(
		"focuses Cancel, and %s keeps the draft and the running turn",
		async (key) => {
			const { user, onSend, onInterrupt } = renderComposer({
				servers: [mockGitHub],
			});

			await pasteAndSend(user, "hello");
			expect(answer("Cancel")).toHaveFocus();
			// The Enter key that sent the message is still down.
			const held = { key: "Enter", repeat: true };
			expect(fireEvent.keyDown(answer("Cancel"), held)).toBe(false);

			await user.keyboard(key);
			await waitFor(() => expect(editor()).toHaveFocus());
			expect(editor().textContent).toBe("hello");
			expect(onSend).not.toHaveBeenCalled();
			expect(onInterrupt).not.toHaveBeenCalled();
		},
	);

	it("asks again after an edit", async () => {
		const { user } = renderComposer({ servers: [mockGitHub] });

		await pasteAndSend(user, "hello");
		await pasteAndSend(user, " again");
		// Only a new prompt takes the focus.
		expect(answer("Cancel")).toHaveFocus();
	});

	it("asks again when the server signs out again", async () => {
		const { user, queryClient } = renderComposer({ servers: [mockGitHub] });
		const reconnect = { name: "Reconnect GitHub" };

		await pasteAndSend(user, "hello");
		await user.click(editor());
		const connected = [{ ...mockGitHub, auth_connected: true }];
		act(() => void queryClient.setQueryData(serversKey, connected));
		await waitForElementToBeRemoved(screen.getByRole("button", reconnect));
		act(() => void queryClient.setQueryData(serversKey, [mockGitHub]));
		await screen.findByRole("button", reconnect);
		await user.keyboard("{Enter}");
		// Only a new prompt takes the focus.
		expect(answer("Cancel")).toHaveFocus();
	});

	it("asks once about a credential and once about the server", async () => {
		const { user, onSend } = renderComposer({
			servers: [mockGitHub],
			experiments: ["fork-mcp-availability", "fork-secret-warnings"],
		});

		await pasteAndSend(user, fixtures.secrets[0].parts.join(""));
		await user.click(answer("Send anyway"));
		expect(onSend).not.toHaveBeenCalled();
		await user.click(answer("Send without it"));
		expect(onSend).toHaveBeenCalledTimes(1);
	});

	it.each([
		{ name: "an attachment", attachments: [mockFile] },
		{
			name: "a skill of that name",
			skills: [{ ...MockSkill, name: "compact" }],
		},
		{ name: "skills that are not loaded", skills: null },
	])("holds a built-in command with $name", async ({ name: _, ...props }) => {
		const { user, onSend } = renderComposer({
			servers: [mockGitHub],
			...props,
		});

		await pasteAndSend(user, "/compact ");
		expect(onSend).not.toHaveBeenCalled();
		await user.click(answer("Send without it"));
		expect(onSend).toHaveBeenCalledTimes(1);
	});

	it.each([
		{ name: "a built-in command", text: "/compact ", on: true },
		{ name: "a message while the experiment is off", text: "hello", on: false },
	])("does not hold $name", async ({ text, on }) => {
		const { user, onSend } = renderComposer({
			servers: [mockGitHub],
			experiments: on ? ["fork-mcp-availability"] : [],
		});

		await pasteAndSend(user, text);
		expect(onSend.mock.calls).toEqual([[text.trim(), undefined]]);
	});

	const hang = () => new Promise<never>(() => {});
	const fail = () => Promise.reject(new Error("unavailable"));
	it.each([
		{ name: "the first load fails", loads: [fail] },
		{ name: "a failed first load is retried", loads: [fail], retry: 1 },
		{ name: "the list loads again after a failure", loads: [fail, hang] },
		{ name: "a cached list is refreshed", loads: [hang], isListCached: true },
		{ name: "no server is selected", loads: [hang], selected: [] },
		{ name: "the experiment is off", loads: [hang], experiments: [] },
	])(
		"sends without a wait when $name",
		async ({ name: _, loads, isListCached = false, ...props }) => {
			const getServers = vi.spyOn(API.experimental, "getMCPServerConfigs");
			for (const load of loads) {
				getServers.mockImplementationOnce(load);
			}
			const { user, onSend, queryClient } = renderComposer({
				servers: [{ ...mockGitHub, auth_connected: true }],
				isListCached,
				...props,
			});
			const failures = () =>
				queryClient.getQueryState(serversKey)?.fetchFailureCount;
			await waitFor(() => expect(failures()).toBe(loads[0] === fail ? 1 : 0));
			if (loads.length > 1) {
				act(() => void queryClient.refetchQueries({ queryKey: serversKey }));
			}

			await pasteAndSend(user, "hello");
			expect(onSend.mock.calls).toEqual([["hello", undefined]]);
		},
	);
});
