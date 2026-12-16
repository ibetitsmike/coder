import { act, renderHook, waitFor } from "@testing-library/react";
import { QueryClientProvider } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as apiModule from "#/api/api";
import { API } from "#/api/api";
import type * as TypesGen from "#/api/typesGenerated";
import { MockChatMessage } from "#/testHelpers/chatEntities";
import { createTestQueryClient } from "#/testHelpers/renderHelpers";
import {
	createMockWebSocket,
	type MockWebSocketServer,
} from "#/testHelpers/websockets";
import { OneWayWebSocket } from "#/utils/OneWayWebSocket";
import {
	selectOrderedMessageIDs,
	selectReconnectState,
	selectStreamState,
	useChatSelector,
	useChatStore,
} from "./chatStore";
import { buildStreamTools } from "./streamState";

// A start_workspace call streams beside a read_file call in one step. The
// stream drops while the workspace is still starting, and the new socket
// replays the step. Issue #601. The rendered cards are in
// ForkParallelWorkspaceStart.stories.tsx, and scroll-follow through the
// reconnect is in AgentChatPage/ForkParallelWorkspaceStartScroll.stories.tsx.

const chatID = "chat-parallel-start-workspace";
const startCallID = "call-start-workspace";
const readCallID = "call-read-file";

const part = (
	messagePart: TypesGen.ChatMessagePart,
): TypesGen.ChatStreamEvent => ({
	type: "message_part",
	chat_id: chatID,
	message_part: { role: "assistant", part: messagePart },
});

const callDelta = (id: string, name: string, delta: string) =>
	part({
		type: "tool-call",
		tool_call_id: id,
		tool_name: name,
		args_delta: delta,
	});

const status = (value: TypesGen.ChatStatus): TypesGen.ChatStreamEvent => ({
	type: "status",
	chat_id: chatID,
	status: { status: value },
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
	status("running"),
	callDelta(startCallID, "start_workspace", '{"workspace_'),
	callDelta(readCallID, "read_file", '{"path":"main'),
	callDelta(startCallID, "start_workspace", 'name":"dev"}'),
	callDelta(readCallID, "read_file", '.go"}'),
	readResult,
];

const assistantMessage: TypesGen.ChatMessage = {
	...MockChatMessage,
	id: 2,
	chat_id: chatID,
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
	chat_id: chatID,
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
				apiRoute: `/api/experimental/chats/${chatID}/stream`,
				websocketInit: (url, protocol) => {
					const [socket, server] = createMockWebSocket(url, protocol);
					servers.push(server);
					return socket;
				},
			}),
	);
	vi.spyOn(API.experimental, "getChatMessages").mockResolvedValue({
		messages: [{ ...MockChatMessage, chat_id: chatID }],
		queued_messages: [],
		has_more: false,
		snapshot_version: 1,
	});

	const queryClient = createTestQueryClient();
	const { result } = renderHook(
		() => {
			const { store } = useChatStore({
				chatID,
				setChatErrorReason: vi.fn(),
				clearChatErrorReason: vi.fn(),
			});
			return {
				streamState: useChatSelector(store, selectStreamState),
				reconnectState: useChatSelector(store, selectReconnectState),
				messageIDs: useChatSelector(store, selectOrderedMessageIDs),
			};
		},
		{
			wrapper: ({ children }) => (
				<QueryClientProvider client={queryClient}>
					{children}
				</QueryClientProvider>
			),
		},
	);

	const publish = (
		server: MockWebSocketServer,
		events: readonly TypesGen.ChatStreamEvent[],
	) =>
		act(() =>
			server.publishMessage(
				new MessageEvent("message", { data: JSON.stringify(events) }),
			),
		);
	// The streamed calls in call order, with their parsed arguments and
	// whether each has finished.
	const streamedCalls = () =>
		buildStreamTools(
			result.current.streamState?.toolCalls,
			result.current.streamState?.toolResults,
		).map(({ id, args, status }) => ({ id, args, status }));
	return { servers, watchChat, publish, result, streamedCalls };
};

const startRunning = {
	id: startCallID,
	args: { workspace_name: "dev" },
	status: "running",
};
const readDone = {
	id: readCallID,
	args: { path: "main.go" },
	status: "completed",
};

afterEach(() => {
	vi.restoreAllMocks();
});

describe("parallel start_workspace stream", () => {
	it("keeps call order and one entry per call across a reconnect", async () => {
		const { servers, watchChat, publish, result, streamedCalls } =
			renderStreamingChat();
		await waitFor(() => expect(servers).toHaveLength(1));
		expect(watchChat).toHaveBeenLastCalledWith(chatID, 1);

		act(() => servers[0].publishOpen(new Event("open")));
		publish(servers[0], runningStep);
		await waitFor(() =>
			expect(streamedCalls()).toEqual([startRunning, readDone]),
		);

		// The stream drops while the workspace is still starting.
		act(() => servers[0].publishClose(new CloseEvent("close")));
		await waitFor(() => expect(result.current.reconnectState).not.toBeNull());
		await waitFor(() => expect(servers).toHaveLength(2), { timeout: 3_000 });
		expect(watchChat).toHaveBeenLastCalledWith(chatID, 1);

		// The new socket replays the step's parts, then the workspace starts.
		act(() => servers[1].publishOpen(new Event("open")));
		publish(servers[1], runningStep);
		await waitFor(() =>
			expect(streamedCalls()).toEqual([startRunning, readDone]),
		);
		expect(result.current.reconnectState).toBeNull();

		publish(servers[1], [startResult]);
		await waitFor(() =>
			expect(streamedCalls()).toEqual([
				{ ...startRunning, status: "completed" },
				readDone,
			]),
		);

		// The durable step replaces the streamed one.
		publish(servers[1], [
			{
				type: "message",
				chat_id: chatID,
				message: assistantMessage,
				snapshot_version: 2,
			},
			{
				type: "message",
				chat_id: chatID,
				message: toolMessage,
				snapshot_version: 3,
			},
			status("waiting"),
		]);
		await waitFor(() => expect(result.current.messageIDs).toEqual([1, 2, 3]));
		expect(streamedCalls()).toEqual([]);

		// An idle stream reconnects silently at the durable version and
		// keeps the same transcript.
		act(() => servers[1].publishClose(new CloseEvent("close")));
		await waitFor(() => expect(servers).toHaveLength(3), { timeout: 3_000 });
		expect(watchChat).toHaveBeenLastCalledWith(chatID, 3);
		expect(result.current.reconnectState).toBeNull();
		act(() => servers[2].publishOpen(new Event("open")));
		publish(servers[2], [status("waiting")]);
		expect(result.current.messageIDs).toEqual([1, 2, 3]);
		expect(streamedCalls()).toEqual([]);
	});
});
