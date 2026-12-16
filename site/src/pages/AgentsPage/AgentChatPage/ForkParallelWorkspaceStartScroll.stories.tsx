import type { Meta, StoryObj } from "@storybook/react-vite";
import { Outlet } from "react-router";
import { expect, screen, spyOn, waitFor, within } from "storybook/test";
import {
	reactRouterOutlet,
	reactRouterParameters,
} from "storybook-addon-remix-react-router";
import { API } from "#/api/api";
import type * as TypesGen from "#/api/typesGenerated";
import { MockChat, MockChatMessage } from "#/testHelpers/chatEntities";
import {
	MockChatModel,
	MockChatModelProviderDescriptor,
} from "#/testHelpers/chatModels";
import {
	MockUserOwner,
	MockUserPreferenceSettings,
} from "#/testHelpers/entities";
import {
	withAuthProvider,
	withDashboardProvider,
	withProxyProvider,
} from "#/testHelpers/storybook";
import type { AgentsPageOutletContext } from "../AgentsPageLayout";
import { buildLongConversation } from "../components/ChatConversation/storyFixtures";
import AgentChatPage from "./AgentChatPage";

// An interaction test in a real browser, excluded from Pixel captures. A
// start_workspace call streams beside a read_file call below a long history.
// The stream drops while the workspace is still starting and the new socket
// replays the step. The transcript must keep following the newest content
// through every stage. Issue #601. The store-level checks are in
// forkParallelWorkspaceStart.test.tsx and the rendered states are in
// ForkParallelWorkspaceStart.stories.tsx.

const chatID = "chat-parallel-start-workspace";
const startCallID = "call-start-workspace";
const readCallID = "call-read-file";
const historyLength = 20;

const chat: TypesGen.Chat = { ...MockChat, id: chatID, status: "running" };

type SocketListener = (event: Event) => void;

// Replaces the browser WebSocket so the play function plays the server side
// of each chat stream connection. Other sockets stay idle.
class FakeSocket {
	static readonly CONNECTING = 0;
	static readonly OPEN = 1;
	static readonly CLOSING = 2;
	static readonly CLOSED = 3;

	readonly url: string;
	readyState = FakeSocket.CONNECTING;
	binaryType: BinaryType = "blob";
	readonly #listeners = new Map<string, Set<SocketListener>>();

	constructor(url: string) {
		this.url = url;
		if (url.includes(`/chats/${chatID}/stream?`)) {
			chatSockets.push(this);
		}
	}

	addEventListener(type: string, listener: SocketListener) {
		const listeners = this.#listeners.get(type) ?? new Set();
		listeners.add(listener);
		this.#listeners.set(type, listeners);
	}

	removeEventListener(type: string, listener: SocketListener) {
		this.#listeners.get(type)?.delete(listener);
	}

	send() {}

	close() {
		this.readyState = FakeSocket.CLOSED;
	}

	get snapshotVersion() {
		return new URL(this.url).searchParams.get("snapshot_version");
	}

	open() {
		this.readyState = FakeSocket.OPEN;
		this.#emit("open", new Event("open"));
	}

	publish(events: readonly TypesGen.ChatStreamEvent[]) {
		this.#emit(
			"message",
			new MessageEvent("message", { data: JSON.stringify(events) }),
		);
	}

	serverClose() {
		this.readyState = FakeSocket.CLOSED;
		this.#emit("close", new CloseEvent("close"));
	}

	#emit(type: string, event: Event) {
		for (const listener of this.#listeners.get(type) ?? []) {
			listener(event);
		}
	}
}

let chatSockets: FakeSocket[] = [];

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
	part({
		type: "tool-result",
		tool_call_id: readCallID,
		tool_name: "read_file",
		result: { content: "package main" },
	}),
];

const savedStep: TypesGen.ChatStreamEvent[] = [
	{
		type: "message",
		chat_id: chatID,
		snapshot_version: 2,
		message: {
			...MockChatMessage,
			id: historyLength + 1,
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
		},
	},
	{
		type: "message",
		chat_id: chatID,
		snapshot_version: 3,
		message: {
			...MockChatMessage,
			id: historyLength + 2,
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
		},
	},
	status("waiting"),
];

const Layout: React.FC = () => (
	<div style={{ height: "600px", display: "flex", flexDirection: "column" }}>
		<Outlet
			context={
				{
					chatErrorReasons: {},
					setChatErrorReason: () => {},
					clearChatErrorReason: () => {},
					navigateAfterArchive: () => {},
					onOpenRenameDialog: () => {},
					activeChatChildren: undefined,
					isSidebarCollapsed: false,
					onToggleSidebarCollapsed: () => {},
					onExpandSidebar: () => {},
					onChatReady: () => {},
				} satisfies AgentsPageOutletContext
			}
		/>
	</div>
);

const meta: Meta<typeof Layout> = {
	title: "pages/AgentsPage/AgentChatPage/ForkParallelWorkspaceStartScroll",
	component: Layout,
	decorators: [withAuthProvider, withDashboardProvider, withProxyProvider()],
	parameters: {
		layout: "fullscreen",
		user: MockUserOwner,
		pixel: { exclude: true },
		reactRouter: reactRouterParameters({
			location: {
				path: `/agents/${chatID}`,
				pathParams: { agentId: chatID },
			},
			routing: reactRouterOutlet(
				{ path: "/agents/:agentId" },
				<AgentChatPage />,
			),
		}),
	},
	beforeEach: () => {
		chatSockets = [];
		const originalWebSocket = window.WebSocket;
		window.WebSocket = FakeSocket as unknown as typeof WebSocket;
		spyOn(API.experimental, "getChat").mockResolvedValue(chat);
		spyOn(API.experimental, "getChatMessages").mockResolvedValue({
			messages: buildLongConversation(chatID, historyLength),
			queued_messages: [],
			has_more: false,
			snapshot_version: 1,
		});
		spyOn(API.experimental, "getChatModels").mockResolvedValue({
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
		spyOn(API, "getUserPreferenceSettings").mockResolvedValue(
			MockUserPreferenceSettings,
		);
		spyOn(API, "checkAuthorization").mockImplementation(async ({ checks }) =>
			Object.fromEntries(Object.keys(checks).map((key) => [key, true])),
		);
		spyOn(API.experimental, "getMCPServerConfigs").mockResolvedValue([]);
		return () => {
			window.WebSocket = originalWebSocket;
		};
	},
};
export default meta;
type Story = StoryObj<typeof Layout>;

export const FollowsNewContentThroughReconnect: Story = {
	play: async () => {
		const viewport = await screen.findByRole("region", { name: "Messages" });
		const toolLabels = () =>
			within(viewport)
				.queryAllByText(
					/^(Starting workspace…|Started dev|Reading main\.go…|Read main\.go)$/,
				)
				.map((element) => element.textContent);
		const endOffset = () => viewport.scrollHeight - viewport.clientHeight;
		// Every stage must leave the newest row in view, at the real
		// browser-computed end of the transcript.
		const expectFollowingEnd = (stage: string) =>
			waitFor(() => {
				expect(endOffset(), stage).toBeGreaterThan(0);
				expect(
					Math.abs(viewport.scrollTop - endOffset()),
					stage,
				).toBeLessThanOrEqual(1);
			});

		await waitFor(() => expect(chatSockets).toHaveLength(1));
		expect(chatSockets[0].snapshotVersion).toBe("1");
		await within(viewport).findByText(/Question 10:/);
		await expectFollowingEnd("history loaded");
		const historyEnd = endOffset();

		chatSockets[0].open();
		chatSockets[0].publish(runningStep);
		await waitFor(() =>
			expect(toolLabels()).toEqual(["Starting workspace…", "Read main.go"]),
		);
		// The step grew the transcript below the old end, so staying at the
		// end means the scroller followed it.
		await waitFor(() => expect(endOffset()).toBeGreaterThan(historyEnd));
		await expectFollowingEnd("running step");

		chatSockets[0].serverClose();
		await screen.findByText(/Reconnecting in/);
		await waitFor(() => expect(chatSockets).toHaveLength(2), {
			timeout: 5_000,
		});
		expect(chatSockets[1].snapshotVersion).toBe("1");
		await expectFollowingEnd("reconnecting");

		chatSockets[1].open();
		chatSockets[1].publish(runningStep);
		await waitFor(() =>
			expect(screen.queryByText(/Reconnecting in/)).not.toBeInTheDocument(),
		);
		expect(toolLabels()).toEqual(["Starting workspace…", "Read main.go"]);
		await expectFollowingEnd("replayed step");

		chatSockets[1].publish([startResult]);
		await waitFor(() =>
			expect(toolLabels()).toEqual(["Started dev", "Read main.go"]),
		);
		await expectFollowingEnd("start result");

		chatSockets[1].publish(savedStep);
		await waitFor(() =>
			expect(toolLabels()).toEqual(["Started dev", "Read main.go"]),
		);
		await expectFollowingEnd("saved step");

		chatSockets[1].serverClose();
		await waitFor(() => expect(chatSockets).toHaveLength(3), {
			timeout: 5_000,
		});
		expect(chatSockets[2].snapshotVersion).toBe("3");
		expect(screen.queryByText(/Reconnecting in/)).not.toBeInTheDocument();
		chatSockets[2].open();
		chatSockets[2].publish([status("waiting")]);
		expect(toolLabels()).toEqual(["Started dev", "Read main.go"]);
		await expectFollowingEnd("idle reconnect");
	},
};
