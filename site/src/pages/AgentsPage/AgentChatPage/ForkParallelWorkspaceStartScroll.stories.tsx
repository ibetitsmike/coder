import type { Meta, StoryObj } from "@storybook/react-vite";
import { Outlet } from "react-router";
import {
	screen,
	spyOn,
	waitForElementToBeRemoved,
	within,
} from "storybook/test";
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
import {
	buildLongConversation,
	pinFixtureClock,
} from "../components/ChatConversation/storyFixtures";
import AgentChatPage from "./AgentChatPage";

// A start_workspace call streams beside a read_file call below a history
// that overflows the transcript. The stream drops while the workspace is
// still starting, and the new socket replays the step. The play functions
// drive that reconnect, and each screenshot shows whether the transcript
// still follows the newest rows. Issue #601. The store-level checks are in
// forkParallelWorkspaceStart.test.tsx.

const chatID = "chat-parallel-start-workspace";
const startCallID = "call-start-workspace";
const readCallID = "call-read-file";
const historyLength = 20;

const chat: TypesGen.Chat = { ...MockChat, id: chatID, status: "running" };

let chatSockets: ChatStreamSocket[] = [];
let notifyChatSocket = () => {};

// Stands in for the browser WebSocket so the play function plays the server
// side of each chat stream connection. Other sockets stay idle.
class ChatStreamSocket extends EventTarget implements WebSocket {
	static readonly CONNECTING = 0;
	static readonly OPEN = 1;
	static readonly CLOSING = 2;
	static readonly CLOSED = 3;
	readonly CONNECTING = 0;
	readonly OPEN = 1;
	readonly CLOSING = 2;
	readonly CLOSED = 3;

	readonly url: string;
	readonly protocol = "";
	readonly extensions = "";
	readonly bufferedAmount = 0;
	binaryType: BinaryType = "blob";
	readyState: WebSocket["readyState"] = ChatStreamSocket.CONNECTING;
	onopen = null;
	onmessage = null;
	onerror = null;
	onclose = null;

	constructor(url: string | URL) {
		super();
		this.url = url.toString();
		if (this.url.includes(`/chats/${chatID}/stream?`)) {
			chatSockets.push(this);
			notifyChatSocket();
		}
	}

	send() {}

	close() {
		this.readyState = ChatStreamSocket.CLOSED;
	}

	open() {
		this.readyState = ChatStreamSocket.OPEN;
		this.dispatchEvent(new Event("open"));
	}

	publish(events: readonly TypesGen.ChatStreamEvent[]) {
		this.dispatchEvent(
			new MessageEvent("message", { data: JSON.stringify(events) }),
		);
	}

	serverClose() {
		this.readyState = ChatStreamSocket.CLOSED;
		this.dispatchEvent(new CloseEvent("close"));
	}
}

function createChatStreamSocket(url: string | URL) {
	return new ChatStreamSocket(url);
}

const chatSocket = (index: number) =>
	new Promise<ChatStreamSocket>((resolve) => {
		notifyChatSocket = () => {
			const socket = chatSockets.at(index);
			if (socket) {
				notifyChatSocket = () => {};
				resolve(socket);
			}
		};
		notifyChatSocket();
	});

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
	part({
		type: "tool-result",
		tool_call_id: startCallID,
		tool_name: "start_workspace",
		result: { workspace_name: "dev" },
	}),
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

// Streams the step on the first socket, drops it, and replays the step on
// the socket the page reconnects with.
const reconnectAndReplay = async () => {
	const viewport = await screen.findByRole("region", { name: "Messages" });
	await within(viewport).findByText(/Question 10:/);
	const first = await chatSocket(0);
	first.open();
	first.publish(runningStep);
	await within(viewport).findByText("Starting workspace…");
	first.serverClose();
	const reconnecting = await screen.findByText(/Reconnecting in/);
	const second = await chatSocket(1);
	second.open();
	second.publish(runningStep);
	await waitForElementToBeRemoved(reconnecting);
	return { viewport, socket: second };
};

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
		const restoreClock = pinFixtureClock();
		chatSockets = [];
		notifyChatSocket = () => {};
		spyOn(window, "WebSocket").mockImplementation(createChatStreamSocket);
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
		return restoreClock;
	},
};
export default meta;
type Story = StoryObj<typeof Layout>;

// The replayed step after the reconnect: the workspace is still starting.
export const ReplayedStepAfterReconnect: Story = {
	play: async () => {
		const { viewport } = await reconnectAndReplay();
		await within(viewport).findByText("Starting workspace…");
	},
};

// The workspace started and the step was saved on the reconnected socket.
export const SavedStepAfterReconnect: Story = {
	play: async () => {
		const { viewport, socket } = await reconnectAndReplay();
		socket.publish(savedStep);
		await within(viewport).findByText("Started dev");
	},
};
