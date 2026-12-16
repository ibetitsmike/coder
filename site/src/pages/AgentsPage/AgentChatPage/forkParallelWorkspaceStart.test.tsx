import { act, screen, waitFor, within } from "@testing-library/react";
import { Outlet } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as apiModule from "#/api/api";
import { API } from "#/api/api";
import type * as TypesGen from "#/api/typesGenerated";
import { MockChat, MockChatMessage } from "#/testHelpers/chatEntities";
import {
	MockChatModel,
	MockChatModelProviderDescriptor,
} from "#/testHelpers/chatModels";
import { MockUserPreferenceSettings } from "#/testHelpers/entities";
import {
	flushLayout,
	setupMessageScrollerLayout,
	viewport,
} from "#/testHelpers/messageScrollerLayout";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import {
	createMockWebSocket,
	type MockWebSocketServer,
} from "#/testHelpers/websockets";
import { OneWayWebSocket } from "#/utils/OneWayWebSocket";
import type { AgentsPageOutletContext } from "../AgentsPageLayout";
import AgentChatPage from "./AgentChatPage";

// A start_workspace call streams beside a read_file call in one step. The
// stream drops while the workspace is still starting, and the new socket
// replays the step. Issue #601.

const chat: TypesGen.Chat = { ...MockChat, status: "running" };
const startCallID = "call-start-workspace";
const readCallID = "call-read-file";

const outletContext: Partial<AgentsPageOutletContext> = {
	chatErrorReasons: {},
	setChatErrorReason: vi.fn(),
	clearChatErrorReason: vi.fn(),
	onChatReady: vi.fn(),
};

const part = (
	messagePart: TypesGen.ChatMessagePart,
): TypesGen.ChatStreamEvent => ({
	type: "message_part",
	chat_id: chat.id,
	message_part: { role: "assistant", part: messagePart },
});

const callDelta = (id: string, name: string, delta: string) =>
	part({
		type: "tool-call",
		tool_call_id: id,
		tool_name: name,
		args_delta: delta,
	});

const readResult = part({
	type: "tool-result",
	tool_call_id: readCallID,
	tool_name: "read_file",
	result: { content: "package main" },
});

const startResult = part({
	type: "tool-result",
	tool_call_id: startCallID,
	tool_name: "start_workspace",
	result: { workspace_name: "dev" },
});

// The two calls' argument fragments arrive interleaved, and read_file
// finishes while the workspace is still starting.
const runningStep: TypesGen.ChatStreamEvent[] = [
	{ type: "status", chat_id: chat.id, status: { status: "running" } },
	callDelta(startCallID, "start_workspace", '{"workspace_'),
	callDelta(readCallID, "read_file", '{"path":"main'),
	callDelta(startCallID, "start_workspace", 'name":"dev"}'),
	callDelta(readCallID, "read_file", '.go"}'),
	readResult,
];

const assistantMessage: TypesGen.ChatMessage = {
	...MockChatMessage,
	id: 2,
	chat_id: chat.id,
	role: "assistant",
	content: [
		{
			type: "tool-call",
			tool_call_id: startCallID,
			tool_name: "start_workspace",
			args: { workspace_name: "dev" },
		},
		{
			type: "tool-call",
			tool_call_id: readCallID,
			tool_name: "read_file",
			args: { path: "main.go" },
		},
	],
};

const toolMessage: TypesGen.ChatMessage = {
	...MockChatMessage,
	id: 3,
	chat_id: chat.id,
	role: "tool",
	content: [
		{
			type: "tool-result",
			tool_call_id: startCallID,
			tool_name: "start_workspace",
			result: { workspace_name: "dev" },
		},
		{
			type: "tool-result",
			tool_call_id: readCallID,
			tool_name: "read_file",
			result: { content: "package main" },
		},
	],
};

const renderStreamingChat = () => {
	const servers: MockWebSocketServer[] = [];
	const watchChat = vi.spyOn(apiModule, "watchChat").mockImplementation(
		() =>
			new OneWayWebSocket({
				apiRoute: `/api/experimental/chats/${chat.id}/stream`,
				websocketInit: (url, protocol) => {
					const [socket, server] = createMockWebSocket(url, protocol);
					servers.push(server);
					return socket;
				},
			}),
	);
	vi.spyOn(API.experimental, "getChat").mockResolvedValue(chat);
	vi.spyOn(API.experimental, "getChatMessages").mockResolvedValue({
		messages: [{ ...MockChatMessage, chat_id: chat.id }],
		queued_messages: [],
		has_more: false,
		snapshot_version: 1,
	});
	vi.spyOn(API.experimental, "getChatModels").mockResolvedValue({
		models: [
			{
				...MockChatModel,
				id: chat.last_model_config_id,
				organization_id: chat.organization_id,
				is_default: true,
			},
		],
		providers: [MockChatModelProviderDescriptor],
		unsupported_providers: [],
	});
	vi.spyOn(API, "getUserPreferenceSettings").mockResolvedValue(
		MockUserPreferenceSettings,
	);
	vi.spyOn(API, "checkAuthorization").mockImplementation(async ({ checks }) =>
		Object.fromEntries(Object.keys(checks).map((key) => [key, true])),
	);
	vi.spyOn(API.experimental, "getMCPServerConfigs").mockResolvedValue([]);

	renderWithAuth(<Outlet context={outletContext} />, {
		path: "/agents",
		route: `/agents/${chat.id}`,
		children: [{ path: ":agentId", element: <AgentChatPage /> }],
	});

	const publish = (
		server: MockWebSocketServer,
		events: readonly TypesGen.ChatStreamEvent[],
	) =>
		act(() =>
			server.publishMessage(
				new MessageEvent("message", { data: JSON.stringify(events) }),
			),
		);
	return { servers, watchChat, publish };
};

// The tool card headers in document order.
const toolLabels = () =>
	within(viewport())
		.queryAllByText(
			/^(Starting workspace…|Started dev|Reading main\.go…|Read main\.go)$/,
		)
		.map((element) => element.textContent);

// Whether the transcript is scrolled to its end, and the end is below the
// fold, so the assertion would fail if the view stopped following.
const expectFollowingEnd = async () => {
	await flushLayout();
	const end = viewport().scrollHeight - viewport().clientHeight;
	expect(end).toBeGreaterThan(0);
	expect(viewport().scrollTop).toBe(end);
};

afterEach(() => {
	vi.restoreAllMocks();
	vi.unstubAllGlobals();
	localStorage.clear();
});

describe("parallel start_workspace stream", () => {
	// Every row is taller than the viewport.
	setupMessageScrollerLayout({ rowHeight: () => 500 });

	it("keeps call order and one card per call across a reconnect", async () => {
		const { servers, watchChat, publish } = renderStreamingChat();
		await screen.findByRole("region", { name: "Messages" });
		await waitFor(() => expect(servers).toHaveLength(1));
		expect(watchChat).toHaveBeenLastCalledWith(chat.id, 1);

		act(() => servers[0].publishOpen(new Event("open")));
		publish(servers[0], runningStep);
		await waitFor(() =>
			expect(toolLabels()).toEqual(["Starting workspace…", "Read main.go"]),
		);
		await expectFollowingEnd();

		// The stream drops while the workspace is still starting.
		act(() => servers[0].publishClose(new CloseEvent("close")));
		await screen.findByText(/Reconnecting in/);
		await waitFor(() => expect(servers).toHaveLength(2), { timeout: 3_000 });
		expect(watchChat).toHaveBeenLastCalledWith(chat.id, 1);

		// The new socket replays the step's parts, then the workspace starts.
		act(() => servers[1].publishOpen(new Event("open")));
		publish(servers[1], runningStep);
		await waitFor(() =>
			expect(toolLabels()).toEqual(["Starting workspace…", "Read main.go"]),
		);
		await expectFollowingEnd();
		expect(screen.queryByText(/Reconnecting in/)).not.toBeInTheDocument();

		publish(servers[1], [startResult]);
		await waitFor(() =>
			expect(toolLabels()).toEqual(["Started dev", "Read main.go"]),
		);
		await expectFollowingEnd();

		// The durable step replaces the streamed one.
		publish(servers[1], [
			{
				type: "message",
				chat_id: chat.id,
				message: assistantMessage,
				snapshot_version: 2,
			},
			{
				type: "message",
				chat_id: chat.id,
				message: toolMessage,
				snapshot_version: 3,
			},
		]);
		await waitFor(() =>
			expect(toolLabels()).toEqual(["Started dev", "Read main.go"]),
		);
		await expectFollowingEnd();

		publish(servers[1], [
			{ type: "status", chat_id: chat.id, status: { status: "waiting" } },
		]);
		await waitFor(() =>
			expect(toolLabels()).toEqual(["Started dev", "Read main.go"]),
		);
		await expectFollowingEnd();

		// An idle stream reconnects silently at the durable version and
		// renders the same transcript.
		act(() => servers[1].publishClose(new CloseEvent("close")));
		await waitFor(() => expect(servers).toHaveLength(3), { timeout: 3_000 });
		expect(watchChat).toHaveBeenLastCalledWith(chat.id, 3);
		expect(screen.queryByText(/Reconnecting in/)).not.toBeInTheDocument();
		act(() => servers[2].publishOpen(new Event("open")));
		publish(servers[2], [
			{ type: "status", chat_id: chat.id, status: { status: "waiting" } },
		]);
		expect(toolLabels()).toEqual(["Started dev", "Read main.go"]);
		await expectFollowingEnd();
	});
});
