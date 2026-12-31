import { act, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { Outlet } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import { API } from "#/api/api";
import * as browserStreamsModule from "#/api/browserStreams";
import type * as TypesGen from "#/api/typesGenerated";
import { MockChat } from "#/testHelpers/chatEntities";
import {
	MockChatModel,
	MockChatModelProviderDescriptor,
} from "#/testHelpers/chatModels";
import { MockUserPreferenceSettings } from "#/testHelpers/entities";
import {
	MockBashStartCallID,
	MockBashStartMessages,
	MockBashTestCallID,
} from "#/testHelpers/forkBashWorkspaceStart";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import { mockWebSocketServer } from "#/testHelpers/websocketServer";
import {
	createMockWebSocket,
	type MockWebSocketServer,
} from "#/testHelpers/websockets";
import { OneWayWebSocket } from "#/utils/OneWayWebSocket";
import type { AgentsPageOutletContext } from "../AgentsPageLayout";
import { toolRenderers } from "../components/ChatElements/tools/Tool";
import AgentChatPage from "./AgentChatPage";

// The bash form of forkParallelWorkspaceStart.test.tsx: the server refuses a
// start_workspace command that shares its step, and the other command runs.
// The cards are in ForkParallelWorkspaceStart.stories.tsx. Issue #601.

const mockRunningChat: TypesGen.Chat = { ...MockChat, status: "running" };
const [userMessage, assistantMessage, refusalMessage, resultMessage] =
	MockBashStartMessages;

const status = (value: TypesGen.ChatStatus): TypesGen.ChatStreamEvent => ({
	type: "status",
	chat_id: mockRunningChat.id,
	status: { status: value },
});

const callDelta = (id: string, delta: string): TypesGen.ChatStreamEvent => ({
	type: "message_part",
	chat_id: mockRunningChat.id,
	message_part: {
		role: "assistant",
		part: {
			type: "tool-call",
			tool_call_id: id,
			tool_name: "bash",
			args_delta: delta,
		},
	},
});

const saved = (message: TypesGen.ChatMessage): TypesGen.ChatStreamEvent => ({
	type: "message",
	chat_id: mockRunningChat.id,
	message,
	snapshot_version: message.id,
});

const streamedStep: TypesGen.ChatStreamEvent[] = [
	status("running"),
	callDelta(MockBashStartCallID, '{"command":"coder tool start_'),
	callDelta(MockBashTestCallID, '{"command":"go test'),
	callDelta(
		MockBashStartCallID,
		'workspace","description":"Start the workspace"}',
	),
	callDelta(MockBashTestCallID, ' ./...","description":"Run the tests"}'),
];

const outletContext: Partial<AgentsPageOutletContext> = {
	chatErrorReasons: {},
	setChatErrorReason: vi.fn(),
	clearChatErrorReason: vi.fn(),
	onChatReady: vi.fn(),
};

const renderChat = () => {
	const sockets: MockWebSocketServer[] = [];
	const watchChat = vi
		.spyOn(browserStreamsModule, "watchChat")
		.mockImplementation(
			() =>
				new OneWayWebSocket({
					apiRoute: `/api/experimental/chats/${mockRunningChat.id}/stream`,
					websocketInit: (url, protocol) => {
						const [socket, socketServer] = createMockWebSocket(url, protocol);
						sockets.push(socketServer);
						return socket;
					},
				}),
		);
	vi.spyOn(API.experimental, "getChat").mockResolvedValue(mockRunningChat);
	vi.spyOn(API.experimental, "getChatMessages").mockResolvedValue({
		messages: [userMessage],
		queued_messages: [],
		has_more: false,
		snapshot_version: 1,
	});
	vi.spyOn(API.experimental, "getChatModels").mockResolvedValue({
		models: [
			{
				...MockChatModel,
				id: mockRunningChat.last_model_config_id,
				organization_id: mockRunningChat.organization_id,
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
	const nestedCallsPath = "/api/v2/chats/fork/:chatId/nested-calls";
	server.use(
		http.get(nestedCallsPath, () =>
			HttpResponse.json({ cursor: 0, calls: [] }),
		),
	);
	mockWebSocketServer(`${nestedCallsPath}/watch`);

	const bash = vi.spyOn(toolRenderers, "bash");
	renderWithAuth(<Outlet context={outletContext} />, {
		path: "/agents",
		route: `/agents/${mockRunningChat.id}`,
		children: [{ path: ":agentId", element: <AgentChatPage /> }],
	});

	const publish = (
		index: number,
		events: readonly TypesGen.ChatStreamEvent[],
	) =>
		act(() =>
			sockets[index].publishMessage(
				new MessageEvent("message", { data: JSON.stringify(events) }),
			),
		);

	return {
		watchChat,
		publish,
		/** Opens the next stream connection and sends its first events. */
		connect: async (
			index: number,
			events: readonly TypesGen.ChatStreamEvent[],
		) => {
			await waitFor(() => expect(sockets).toHaveLength(index + 1), {
				timeout: 3_000,
			});
			act(() => sockets[index].publishOpen(new Event("open")));
			publish(index, events);
		},
		drop: (index: number) =>
			act(() => sockets[index].publishClose(new CloseEvent("close"))),
		/** The bash calls in the order of their first render since reset. */
		cards: () => [
			...new Map(
				bash.mock.calls.map(([{ toolCallId, args, status, isError }]) => [
					toolCallId,
					{ args, status, isError },
				]),
			).values(),
		],
		reset: () => bash.mockClear(),
	};
};

const startCard = {
	args: {
		command: "coder tool start_workspace",
		description: "Start the workspace",
	},
	status: "running",
	isError: false,
};
const testCard = {
	args: { command: "go test ./...", description: "Run the tests" },
	status: "running",
	isError: false,
};
const refusedCard = { ...startCard, status: "error", isError: true };

afterEach(() => {
	vi.restoreAllMocks();
});

describe("start_workspace in bash beside another command", () => {
	it("keeps the order and the refusal across reconnects", {
		timeout: 20_000,
	}, async () => {
		const { watchChat, connect, publish, drop, cards, reset } = renderChat();
		await screen.findByRole("region", { name: "Messages" }, { timeout: 5_000 });

		// The stream drops inside both commands, and the next one replays them.
		await connect(0, streamedStep.slice(0, 3));
		await waitFor(() => expect(cards()).toHaveLength(2));
		drop(0);
		reset();
		await connect(1, streamedStep);
		expect(watchChat).toHaveBeenLastCalledWith(mockRunningChat.id, 1);
		await waitFor(() => expect(cards()).toEqual([startCard, testCard]));

		// The refusal is saved with the step, while the other command runs.
		reset();
		publish(1, [saved(assistantMessage), saved(refusalMessage)]);
		await waitFor(() => expect(cards()).toEqual([refusedCard, testCard]));

		drop(1);
		reset();
		await connect(2, [status("running")]);
		expect(watchChat).toHaveBeenLastCalledWith(mockRunningChat.id, 3);
		publish(2, [saved(resultMessage), status("waiting")]);
		// The steps of an ended turn fold.
		await userEvent.click(
			await screen.findByRole("button", { name: /^(Worked|Completed)/ }),
		);
		await waitFor(() =>
			expect(cards()).toEqual([
				refusedCard,
				{ ...testCard, status: "completed" },
			]),
		);
	});
});
