import { expect, type Page, test, type WebSocketRoute } from "@playwright/test";
import type * as TypesGen from "#/api/typesGenerated";
import { MockChat, MockChatMessage } from "#/testHelpers/chatEntities";
import {
	MockChatModel,
	MockChatModelProviderDescriptor,
} from "#/testHelpers/chatModels";
import { login } from "../../helpers";
import { beforeCoderTest } from "../../hooks";

// A start_workspace call streams beside a read_file call below a long
// history. The stream drops while the workspace is still starting and the new
// socket replays the step. The transcript must keep following the newest
// content through every stage, measured on the real browser layout. The chat
// API and its stream are routed; the rest of the page talks to coderd.
// Issue #601. The store-level checks are in forkParallelWorkspaceStart.test.tsx
// and the rendered states are in ForkParallelWorkspaceStart.stories.tsx.

const chatID = "6c0f7a52-3d1e-4b8a-9f60-601601601601";
const startCallID = "call-start-workspace";
const readCallID = "call-read-file";
const historyLength = 20;

const history = (): TypesGen.ChatMessage[] =>
	Array.from({ length: historyLength }, (_, index) => {
		const id = index + 1;
		const turn = Math.ceil(id / 2);
		const role: TypesGen.ChatMessageRole = id % 2 === 1 ? "user" : "assistant";
		return {
			...MockChatMessage,
			id,
			chat_id: chatID,
			role,
			content: [
				{
					type: "text",
					text:
						role === "user"
							? `Question ${turn}: Can you explain concept ${turn} in detail?`
							: `Here is a detailed explanation of concept ${turn}. `.repeat(4),
				},
			],
		};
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

const publish = (
	socket: WebSocketRoute,
	events: readonly TypesGen.ChatStreamEvent[],
) => socket.send(JSON.stringify(events));

const snapshotVersion = (socket: WebSocketRoute) =>
	new URL(socket.url()).searchParams.get("snapshot_version");

const routeChat = async (page: Page, sockets: WebSocketRoute[]) => {
	const meResponse = await page.request.get("/api/v2/users/me");
	expect(meResponse.ok()).toBe(true);
	const me: TypesGen.User = await meResponse.json();
	const chat: TypesGen.Chat = {
		...MockChat,
		id: chatID,
		organization_id: me.organization_ids[0],
		owner_id: me.id,
		owner_username: me.username,
		owner_name: me.name,
		last_model_config_id: MockChatModel.id,
		status: "running",
	};
	const models: TypesGen.OrganizationChatModelsResponse = {
		models: [
			{
				...MockChatModel,
				organization_id: chat.organization_id,
				is_default: true,
			},
		],
		providers: [MockChatModelProviderDescriptor],
		unsupported_providers: [],
	};
	const messages: TypesGen.ChatMessagesResponse = {
		messages: history(),
		queued_messages: [],
		has_more: false,
		snapshot_version: 1,
	};

	await page.route(
		(url) => url.pathname === `/api/v2/chats/${chatID}`,
		(route) => route.fulfill({ json: chat }),
	);
	await page.route(
		(url) => url.pathname === `/api/v2/chats/${chatID}/messages`,
		(route) => route.fulfill({ json: messages }),
	);
	const prompts: TypesGen.ChatPromptsResponse = { prompts: [] };
	await page.route(
		(url) => url.pathname === `/api/v2/chats/${chatID}/prompts`,
		(route) => route.fulfill({ json: prompts }),
	);
	await page.route(
		(url) => url.pathname.endsWith("/chats/models"),
		(route) => route.fulfill({ json: models }),
	);
	await page.route(
		(url) => url.pathname.endsWith("/mcp-servers"),
		(route) => route.fulfill({ json: [] }),
	);
	await page.routeWebSocket(
		(url) => url.pathname === `/api/v2/chats/${chatID}/stream`,
		(socket) => {
			sockets.push(socket);
		},
	);
};

test.beforeEach(async ({ page }) => {
	beforeCoderTest(page);
	await login(page);
});

test("follows new content through a stream reconnect", async ({ page }) => {
	const sockets: WebSocketRoute[] = [];
	await routeChat(page, sockets);
	await page.goto(`/agents/${chatID}`, { waitUntil: "domcontentloaded" });

	const viewport = page.getByRole("region", { name: "Messages" });
	const toolLabels = viewport.getByText(
		/^(Starting workspace…|Started dev|Reading main\.go…|Read main\.go)$/,
	);
	const reconnecting = page.getByText(/Reconnecting in/);
	const geometry = () =>
		viewport.evaluate((element) => ({
			top: element.scrollTop,
			end: element.scrollHeight - element.clientHeight,
		}));
	// Every stage must leave the newest row in view, at the browser-computed
	// end of the transcript.
	const expectFollowingEnd = async (stage: string) => {
		await expect
			.poll(async () => {
				const { top, end } = await geometry();
				return end > 0 ? Math.abs(top - end) : Number.POSITIVE_INFINITY;
			}, stage)
			.toBeLessThanOrEqual(1);
	};

	await expect.poll(() => sockets.length).toBe(1);
	expect(snapshotVersion(sockets[0])).toBe("1");
	await expect(viewport.getByText(/Question 10:/)).toHaveCount(1);
	await expectFollowingEnd("history loaded");
	const historyEnd = (await geometry()).end;

	publish(sockets[0], runningStep);
	await expect(toolLabels).toHaveText(["Starting workspace…", "Read main.go"]);
	// The step grew the transcript below the old end, so staying at the end
	// means the scroller followed it.
	await expect
		.poll(async () => (await geometry()).end)
		.toBeGreaterThan(historyEnd);
	await expectFollowingEnd("running step");

	await sockets[0].close();
	await expect(reconnecting).toHaveCount(1);
	await expect.poll(() => sockets.length, { timeout: 5_000 }).toBe(2);
	expect(snapshotVersion(sockets[1])).toBe("1");
	await expectFollowingEnd("reconnecting");

	publish(sockets[1], runningStep);
	await expect(reconnecting).toHaveCount(0);
	await expect(toolLabels).toHaveText(["Starting workspace…", "Read main.go"]);
	await expectFollowingEnd("replayed step");

	publish(sockets[1], [startResult]);
	await expect(toolLabels).toHaveText(["Started dev", "Read main.go"]);
	await expectFollowingEnd("start result");

	publish(sockets[1], savedStep);
	await expect(toolLabels).toHaveText(["Started dev", "Read main.go"]);
	await expectFollowingEnd("saved step");

	await sockets[1].close();
	await expect.poll(() => sockets.length, { timeout: 5_000 }).toBe(3);
	expect(snapshotVersion(sockets[2])).toBe("3");
	await expect(reconnecting).toHaveCount(0);
	publish(sockets[2], [status("waiting")]);
	await expect(toolLabels).toHaveText(["Started dev", "Read main.go"]);
	await expectFollowingEnd("idle reconnect");
});
