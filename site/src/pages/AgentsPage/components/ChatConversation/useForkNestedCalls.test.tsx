import { act, fireEvent, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { useEffect } from "react";
import { QueryClientProvider } from "react-query";
import { createMemoryRouter, RouterProvider } from "react-router";
import { defaultUrlTransform } from "streamdown";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as nestedCallsAPI from "#/api/forkChatNestedCalls";
import * as workflowsAPI from "#/api/forkWorkflows";
import { chatEntityKey } from "#/api/queries/chats";
import { preferenceSettingsKey } from "#/api/queries/users";
import type {
	ChatMessage,
	ChatNestedCall,
	ChatNestedCallEvent,
	ChatStatus,
} from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockACPSessionArgs,
	MockACPTranscriptDeltas,
	MockACPWaitingResult,
	MockACPWaitResult,
} from "#/testHelpers/acp";
import { MockChat, MockOpenPreviewResult } from "#/testHelpers/chatEntities";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import {
	MockBashMessages,
	mockNestedCall,
} from "#/testHelpers/forkNestedCalls";
import {
	MockChatWorkflowRunDetail,
	MockForkWorkflowRunId,
	MockForkWorkflowStartedResult,
	seedChatWriteAccess,
} from "#/testHelpers/forkWorkflows";
import {
	createTestQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import { mockWebSocketServer } from "#/testHelpers/websocketServer";
import { OneWayWebSocket } from "#/utils/OneWayWebSocket";
import { MessageScroller } from "#/vendor/message-scroller";
import { ChatWorkspaceContext } from "../../context/ChatWorkspaceContext";
import { toolRenderers } from "../ChatElements/tools/Tool";
import { ChatPageTimeline } from "../ChatPageContent";
import * as nestedCallsAlertModule from "../ForkNestedCallsAlert";
import {
	FORK_WORKFLOW_RESUME_EVENT,
	forkWorkflowResumeEventForChat,
} from "../ForkWorkflows/forkWorkflowResume";
import { createChatStore } from "./chatStore";
import * as nestedCallsModule from "./ForkNestedCalls";
import * as nestedToolsModule from "./forkNestedTools";
import {
	MockAsyncQuestionResult,
	MockCollapsedShellPreferences,
} from "./storyFixtures";

const nestedCallsPath = "/api/v2/chats/fork/:chatId/nested-calls";

type SnapshotAnswer =
	| { cursor: number; calls: ChatNestedCall[]; next_page?: string }
	| { status: number };

/** Answers each snapshot request in turn, the last answer again after that. */
const serveSnapshots = (
	...answers: (SnapshotAnswer | Promise<SnapshotAnswer>)[]
) => {
	const requests: string[] = [];
	server.use(
		http.get(nestedCallsPath, async ({ request }) => {
			const next = answers[Math.min(requests.length, answers.length - 1)];
			requests.push(new URL(request.url).search);
			const answer = await next;
			return "status" in answer
				? HttpResponse.json({ message: "No." }, answer)
				: HttpResponse.json(answer);
		}),
	);
	return requests;
};

type TimelineOptions = Pick<
	React.ComponentProps<typeof ChatPageTimeline>,
	"onImplementPlan" | "onSendAskUserQuestionResponse"
> & {
	keepsStepsFolded?: boolean;
	onOpenPreview?: () => void;
};

const renderTimeline = (
	messages: ChatMessage[],
	status: ChatStatus,
	{
		keepsStepsFolded = false,
		onOpenPreview = vi.fn(),
		...handlers
	}: TimelineOptions = {},
) => {
	const store = createChatStore();
	store.seed({
		messages,
		queued_messages: [],
		has_more: false,
		snapshot_version: 1,
	});
	store.applyServerChatStatus(status);
	const queryClient = createTestQueryClient();
	queryClient.setDefaultOptions({ queries: { retryDelay: 0 } });
	queryClient.setQueryData(
		preferenceSettingsKey,
		MockCollapsedShellPreferences,
	);
	const router = createMemoryRouter(
		[
			{
				path: "/agents/:agentId",
				element: (
					<ChatWorkspaceContext
						value={{
							workspaceId: MockOpenPreviewResult.workspace_id,
							agentName: MockOpenPreviewResult.agent_name,
							previewAccess: { open: onOpenPreview },
						}}
					>
						<MessageScroller.Provider autoScroll defaultScrollPosition="end">
							<ChatPageTimeline
								organizationId="organization-id"
								store={store}
								persistedError={undefined}
								hasMoreMessages={false}
								isFetchingMoreMessages={false}
								hasFetchMoreError={false}
								onFetchMoreMessages={vi.fn()}
								urlTransform={defaultUrlTransform}
								mcpServers={[]}
								isReadOnly={false}
								chat={{ id: MockChat.id }}
								{...handlers}
							/>
						</MessageScroller.Provider>
					</ChatWorkspaceContext>
				),
			},
		],
		{ initialEntries: [`/agents/${MockChat.id}`] },
	);
	const { unmount } = renderComponent(
		<QueryClientProvider client={queryClient}>
			<DashboardContext.Provider
				value={{
					entitlements: MockEntitlements,
					experiments: ["fork-workflows"],
					appearance: MockAppearanceConfig,
					buildInfo: MockBuildInfo,
					organizations: [MockDefaultOrganization],
					showOrganizations: false,
					canViewOrganizationSettings: false,
				}}
			>
				<RouterProvider router={router} />
			</DashboardContext.Provider>
		</QueryClientProvider>,
	);
	if (!keepsStepsFolded) {
		for (const summary of screen.queryAllByRole("button", {
			name: /^(Work(ing|ed)|Completed)\b/,
			expanded: false,
		})) {
			fireEvent.click(summary);
		}
	}
	return { store, queryClient, router, unmount };
};

const nextTurn = MockBashMessages.map((message) => ({
	...message,
	id: message.id + 10,
	content: message.content?.map((part) =>
		"tool_call_id" in part ? { ...part, tool_call_id: "call-next" } : part,
	),
}));

/** Its answer goes to every message, so it must not change for no reason. */
const answeredQuestion: ChatMessage[] = [
	{
		...MockBashMessages[1],
		id: 21,
		content: [
			{
				type: "tool-call",
				tool_call_id: "call-question",
				tool_name: "ask_user_question",
				args: {},
			},
			{
				type: "tool-result",
				tool_call_id: "call-question",
				tool_name: "ask_user_question",
				result: { questions: [] },
			},
		],
	},
	{
		...MockBashMessages[0],
		id: 22,
		content: [{ type: "text", text: "Use docker" }],
	},
];

/** Records the call ID of each rendered bash group and nested card. */
const spyOnRenders = () => {
	const group = vi.spyOn(nestedCallsModule, "ForkNestedCalls");
	const card = vi.spyOn(toolRenderers, "list_templates");
	const failedCard = vi.spyOn(toolRenderers, "read_skill");
	const question = vi.spyOn(toolRenderers, "ask_user_question");
	return {
		reset: () => {
			group.mockClear();
			card.mockClear();
		},
		groups: () => group.mock.calls.map(([{ toolCallId }]) => toolCallId),
		cards: () => card.mock.calls.map(([{ toolCallId }]) => toolCallId),
		/** How many completed calls, failed calls and questions rendered. */
		counts: () =>
			[card, failedCard, question].map(
				({ mock }) =>
					new Set(mock.calls.map(([{ toolCallId }]) => toolCallId)).size,
			),
	};
};

const nestedCount = (count: number) =>
	screen.findByRole("button", {
		name: `${count} tool ${count === 1 ? "call" : "calls"}`,
	});

const eventOf = (cursor: number, call: ChatNestedCall): string =>
	JSON.stringify({
		cursor,
		event: {
			version: "coder-tool/v1",
			key: call.key,
			seq: call.seq,
			state: call.state,
			at: call.created_at,
			tool_id: call.tool_id,
		},
		call,
	} satisfies ChatNestedCallEvent);

afterEach(() => {
	vi.restoreAllMocks();
	vi.useRealTimers();
});

describe("useForkNestedCalls", () => {
	it("sends no request and opens no socket without a bash call", async () => {
		const requests = serveSnapshots({ cursor: 0, calls: [] });
		const socket = mockWebSocketServer(`${nestedCallsPath}/watch`);
		const { store } = renderTimeline([MockBashMessages[0]], "running");
		await screen.findByText("Which templates can I use?");
		expect(socket.connections).toHaveLength(0);

		// The first request is the one for the bash call that arrives later.
		act(() => store.upsertDurableMessages(MockBashMessages.slice(1)));
		await socket.connection();
		expect(requests).toEqual(["?min_message_id=2&limit=200"]);
		expect(socket.connections).toHaveLength(1);
	});

	it("reads every page of an idle chat and opens no socket", async () => {
		const requests = serveSnapshots(
			{ cursor: 7, calls: [mockNestedCall(1)], next_page: "page-2" },
			{ cursor: 7, calls: [mockNestedCall(2)] },
		);
		const socket = mockWebSocketServer(`${nestedCallsPath}/watch`);
		renderTimeline(MockBashMessages, "waiting");
		await nestedCount(2);
		expect(requests).toEqual([
			"?min_message_id=2&limit=200",
			"?page=page-2&limit=200",
		]);
		expect(socket.connections).toHaveLength(0);
	});

	it("follows an active chat and goes on after the last event", async () => {
		serveSnapshots({ cursor: 7, calls: [mockNestedCall(1)] });
		const socket = mockWebSocketServer(`${nestedCallsPath}/watch`);
		const { store } = renderTimeline(MockBashMessages, "running");
		const first = await socket.connection();
		expect(first.url.searchParams.get("after")).toBe("7");

		act(() => {
			first.send(eventOf(8, mockNestedCall(2, { state: "started" })));
			first.send(eventOf(9, mockNestedCall(2)));
			// A late copy of an older state changes nothing.
			first.send(eventOf(9, mockNestedCall(2, { state: "started" })));
		});
		await nestedCount(2);

		// The chat stops, so the watch ends after its last reads.
		vi.useFakeTimers({ shouldAdvanceTime: true });
		act(() => store.applyServerChatStatus("waiting"));
		await act(() => vi.advanceTimersByTimeAsync(5_000));
		vi.useRealTimers();
		expect(socket.connections).toHaveLength(1);

		act(() => store.applyServerChatStatus("running"));
		const second = await socket.connection(1);
		expect(second.url.searchParams.get("after")).toBe("9");
	});

	it("reconnects a dropped watch before it stops", async () => {
		vi.useFakeTimers({ shouldAdvanceTime: true });
		serveSnapshots({ cursor: 7, calls: [mockNestedCall(1)] });
		const socket = mockWebSocketServer(`${nestedCallsPath}/watch`);
		const { store } = renderTimeline(MockBashMessages, "running");
		const first = await socket.connection();
		act(() => first.send(eventOf(8, mockNestedCall(2))));
		await nestedCount(2);

		// The connection drops just before the watch would stop.
		act(() => store.applyServerChatStatus("waiting"));
		await act(() => vi.advanceTimersByTimeAsync(4_800));
		act(() => first.close());
		const second = await socket.connection(1);
		expect(second.url.searchParams.get("after")).toBe("8");
	});

	it("reports a paused watch after 10 seconds, until it is back", async () => {
		vi.useFakeTimers({ shouldAdvanceTime: true });
		const open = mockNestedCall(2, { state: "started" });
		serveSnapshots({ cursor: 7, calls: [mockNestedCall(1), open] });
		const socket = mockWebSocketServer(`${nestedCallsPath}/watch`);
		const attach = vi.spyOn(nestedToolsModule, "forkAttachNestedTools");
		const isPaused = () => attach.mock.lastCall?.[3];
		renderTimeline(MockBashMessages, "waiting");
		const first = await socket.connection();
		await nestedCount(2);

		const refuse = vi
			.spyOn(nestedCallsAPI, "watchChatNestedCalls")
			.mockImplementation(
				() =>
					new OneWayWebSocket({
						apiRoute: "/api/v2/refused",
						websocketInit: (url) => {
							const socket = new WebSocket(url);
							socket.close();
							return socket;
						},
					}),
			);
		act(() => first.close());
		await act(() => vi.advanceTimersByTimeAsync(9_000));
		expect(isPaused()).toBe(false);
		await act(() => vi.advanceTimersByTimeAsync(1_500));
		expect(isPaused()).toBe(true);
		expect(refuse.mock.calls.length).toBeGreaterThan(1);

		refuse.mockRestore();
		await act(() => vi.advanceTimersByTimeAsync(15_000));
		const second = await socket.connection(1);
		await waitFor(() => expect(isPaused()).toBe(false));
		expect(second.url.searchParams.get("after")).toBe("7");
	});

	it("watches after a slow first read when the chat stopped", async () => {
		vi.useFakeTimers({ shouldAdvanceTime: true });
		const snapshot = Promise.withResolvers<SnapshotAnswer>();
		serveSnapshots(snapshot.promise);
		const socket = mockWebSocketServer(`${nestedCallsPath}/watch`);
		const { store } = renderTimeline(MockBashMessages, "running");
		act(() => store.applyServerChatStatus("waiting"));
		await act(() => vi.advanceTimersByTimeAsync(6_000));

		snapshot.resolve({ cursor: 7, calls: [mockNestedCall(1)] });
		const { url } = await socket.connection();
		expect(url.searchParams.get("after")).toBe("7");
	});

	it("renders no card of an older message for streamed text", async () => {
		serveSnapshots({ cursor: 7, calls: [mockNestedCall(1)] });
		const socket = mockWebSocketServer(`${nestedCallsPath}/watch`);
		const renders = spyOnRenders();
		const { store } = renderTimeline(
			[...MockBashMessages, ...answeredQuestion],
			"running",
		);
		await socket.connection();
		await nestedCount(1);
		act(() => store.applyMessagePart({ type: "text", text: "The first" }));
		renders.reset();

		act(() => store.applyMessagePart({ type: "text", text: " token" }));
		expect(renders.groups()).toEqual([]);
		expect(renders.cards()).toEqual([]);
	});

	it("renders only the bash card that an event belongs to", async () => {
		const nextCall = { messageID: 12, bashCallID: "call-next" };
		serveSnapshots({
			cursor: 7,
			calls: [mockNestedCall(1), mockNestedCall(2, nextCall)],
		});
		const socket = mockWebSocketServer(`${nestedCallsPath}/watch`);
		const renders = spyOnRenders();
		renderTimeline(
			[...MockBashMessages, ...nextTurn, ...answeredQuestion],
			"running",
		);
		const watch = await socket.connection();
		await waitFor(() => expect(new Set(renders.cards()).size).toBe(2));
		renders.reset();

		const added = mockNestedCall(3, nextCall);
		act(() => watch.send(eventOf(8, added)));
		await nestedCount(2);
		expect(new Set(renders.groups())).toEqual(new Set(["call-next"]));
		expect(renders.cards()).toEqual([added.key.request_id]);
	});

	it("follows an open call of an idle chat", async () => {
		serveSnapshots({
			cursor: 7,
			calls: [mockNestedCall(1, { state: "started" })],
		});
		const socket = mockWebSocketServer(`${nestedCallsPath}/watch`);
		renderTimeline(MockBashMessages, "waiting");
		const { url } = await socket.connection();
		expect(url.searchParams.get("after")).toBe("7");
	});

	it("reads only the older messages that load later", async () => {
		const requests = serveSnapshots(
			{ cursor: 7, calls: [mockNestedCall(2, { messageID: 12 })] },
			{ cursor: 9, calls: [mockNestedCall(1)] },
		);
		const socket = mockWebSocketServer(`${nestedCallsPath}/watch`);
		const newerMessages = MockBashMessages.map((message) => ({
			...message,
			id: message.id + 10,
		}));
		const { store } = renderTimeline(newerMessages, "waiting");
		await nestedCount(1);
		act(() => store.upsertDurableMessages(MockBashMessages));
		await waitFor(() =>
			expect(requests).toEqual([
				"?min_message_id=12&limit=200",
				"?min_message_id=2&before_message_id=12&limit=200",
			]),
		);

		// The later read does not move the cursor past unseen events.
		act(() => store.applyServerChatStatus("running"));
		const { url } = await socket.connection();
		expect(url.searchParams.get("after")).toBe("7");
	});

	it("renders a part of the calls of a long script", async () => {
		const failures = Array.from({ length: 30 }, (_, index) =>
			mockNestedCall(index + 201, {
				tool_id: "builtin:read_skill",
				input: { name: "deploy" },
				error: { code: "tool_failed", message: "skill not found" },
			}),
		);
		const question = mockNestedCall(231, {
			tool_id: "builtin:ask_user_question",
			input: { questions: [] },
			text: '{"questions":[]}',
		});
		serveSnapshots({
			cursor: 7,
			calls: [
				...Array.from({ length: 200 }, (_, index) => mockNestedCall(index + 1)),
				...failures,
				question,
			],
		});
		const renders = spyOnRenders();
		// Role queries are slow next to hundreds of full cards.
		vi.spyOn(toolRenderers, "list_templates").mockReturnValue(null);
		vi.spyOn(toolRenderers, "read_skill").mockReturnValue(null);
		renderTimeline(MockBashMessages, "waiting");
		const header = await screen.findByRole("button", {
			name: "231 tool calls, 30 failed",
		});
		expect(renders.counts()).toEqual([0, 20, 1]);

		await userEvent.click(header);
		expect(renders.counts()).toEqual([100, 20, 1]);

		const showMore = () =>
			userEvent.click(screen.getByRole("button", { name: /^Show more/ }));
		await showMore();
		expect(renders.counts()).toEqual([200, 20, 1]);
		await showMore();
		expect(renders.counts()).toEqual([200, 30, 1]);
	});

	it("keeps Retry in place until a failed read has its calls", async () => {
		const failure = { status: 400 };
		const retried = Promise.withResolvers<SnapshotAnswer>();
		const alert = vi.spyOn(nestedCallsAlertModule, "ForkNestedCallsAlert");
		const requests = serveSnapshots(
			failure,
			failure,
			failure,
			failure,
			retried.promise,
		);
		renderTimeline(MockBashMessages, "waiting");
		await userEvent.click(await screen.findByRole("button", { name: "Retry" }));
		await waitFor(() => expect(alert.mock.lastCall?.[0].isRetrying).toBe(true));
		expect(requests).toHaveLength(5);

		retried.resolve({ cursor: 7, calls: [mockNestedCall(1)] });
		await nestedCount(1);
		expect(requests).toHaveLength(5);
	});

	it("keeps a pinned card mounted when the group opens and closes", async () => {
		const onMount = vi.fn();
		const onUnmount = vi.fn();
		vi.spyOn(toolRenderers, "read_skill").mockImplementation(() => {
			useEffect(() => {
				onMount();
				return onUnmount;
			}, []);
			return null;
		});
		serveSnapshots({
			cursor: 7,
			calls: [
				...Array.from({ length: 29 }, (_, index) => mockNestedCall(index + 1)),
				mockNestedCall(30, {
					tool_id: "builtin:read_skill",
					input: { name: "deploy" },
					error: { code: "tool_failed", message: "skill not found" },
				}),
			],
		});
		renderTimeline(MockBashMessages, "waiting");
		const header = await nestedCount(30);
		expect(onMount).toHaveBeenCalledTimes(1);

		await userEvent.click(header);
		await userEvent.click(header);
		expect(onMount).toHaveBeenCalledTimes(1);
		expect(onUnmount).not.toHaveBeenCalled();
	});

	it("does not read again or watch without access", async () => {
		const alert = vi.spyOn(nestedCallsAlertModule, "ForkNestedCallsAlert");
		const requests = serveSnapshots({ status: 404 });
		const socket = mockWebSocketServer(`${nestedCallsPath}/watch`);
		const { queryClient } = renderTimeline(MockBashMessages, "running");
		await waitFor(() => expect(requests).toHaveLength(1));
		await waitFor(() => expect(queryClient.isFetching()).toBe(0));
		expect(requests).toHaveLength(1);
		expect(socket.connections).toHaveLength(0);
		expect(alert).not.toHaveBeenCalled();
	});

	it("refreshes the chat once a command changed its workspace", async () => {
		const create = (n: number, state: "started" | "completed") =>
			mockNestedCall(n, { tool_id: "builtin:create_workspace", state });
		serveSnapshots({ cursor: 7, calls: [create(1, "completed")] });
		const socket = mockWebSocketServer(`${nestedCallsPath}/watch`);
		const { queryClient } = renderTimeline(MockBashMessages, "running");
		const chatKey = chatEntityKey(MockChat.id);
		queryClient.setQueryData(chatKey, MockChat);
		const isRefreshed = () => queryClient.getQueryState(chatKey)?.isInvalidated;
		const watch = await socket.connection();
		await nestedCount(1);

		act(() => watch.send(eventOf(8, create(2, "started"))));
		await nestedCount(2);
		expect(isRefreshed()).toBe(false);
		act(() => watch.send(eventOf(9, create(2, "completed"))));
		await waitFor(() => expect(isRefreshed()).toBe(true));
	});

	it("keeps an open call out of the folded steps of an ended turn", async () => {
		serveSnapshots({
			cursor: 7,
			calls: [mockNestedCall(1), mockNestedCall(2, { state: "started" })],
		});
		mockWebSocketServer(`${nestedCallsPath}/watch`);
		const renders = spyOnRenders();
		renderTimeline(MockBashMessages, "waiting", { keepsStepsFolded: true });
		await waitFor(() => expect(renders.groups()).toContain("call-bash"));
	});
});

describe("controls of nested calls", () => {
	const askCall = (isAsync: boolean) =>
		mockNestedCall(1, {
			tool_id: "builtin:ask_user_question",
			input: { questions: MockAsyncQuestionResult.questions },
			text: JSON.stringify({ ...MockAsyncQuestionResult, async: isAsync }),
		});

	it("sends the answer of an async question with its own ID", async () => {
		const call = askCall(true);
		serveSnapshots({ cursor: 7, calls: [call] });
		const onSendAskUserQuestionResponse = vi.fn();
		const render = () =>
			renderTimeline(MockBashMessages, "waiting", {
				onSendAskUserQuestionResponse,
			});
		const { unmount } = render();
		await userEvent.click(
			await screen.findByRole("radio", { name: /^Frontend/ }),
		);

		// The draft belongs to the nested call, so it is there after a reload.
		unmount();
		render();
		await userEvent.click(
			await screen.findByRole("button", { name: "Submit" }),
		);
		expect(onSendAskUserQuestionResponse).toHaveBeenCalledExactlyOnceWith(
			`Answer to ask_user_question call ${call.key.request_id}:\nFrontend first, then the API.`,
		);
	});

	it("takes the answer of a blocking question in a folded turn", async () => {
		serveSnapshots({ cursor: 7, calls: [askCall(false)] });
		const onSendAskUserQuestionResponse = vi.fn();
		renderTimeline(MockBashMessages, "waiting", {
			onSendAskUserQuestionResponse,
			keepsStepsFolded: true,
		});
		await userEvent.click(
			await screen.findByRole("radio", { name: /^Frontend/ }),
		);
		await userEvent.click(screen.getByRole("button", { name: "Submit" }));
		expect(onSendAskUserQuestionResponse).toHaveBeenCalledExactlyOnceWith(
			"Frontend first, then the API.",
		);
	});

	it("streams the activity of an ACP agent to its own card", async () => {
		const wait = (options: Parameters<typeof mockNestedCall>[1]) =>
			mockNestedCall(1, {
				tool_id: "builtin:acp_wait_agent",
				input: MockACPSessionArgs,
				...options,
			});
		const user_result = JSON.parse(JSON.stringify(MockACPWaitResult));
		serveSnapshots({ cursor: 7, calls: [wait({ state: "started" })] });
		const socket = mockWebSocketServer(`${nestedCallsPath}/watch`);
		const card = vi.spyOn(toolRenderers, "acp_wait_agent");
		const bash = vi.spyOn(toolRenderers, "bash");
		const { store } = renderTimeline(MockBashMessages.slice(0, 2), "running");
		const watch = await socket.connection();

		act(() =>
			store.applyMessagePart({
				type: "tool-result",
				tool_call_id: "call-bash",
				tool_name: "acp_wait_agent",
				result_delta: MockACPTranscriptDeltas.slice(0, 3).join(""),
			}),
		);
		await waitFor(() =>
			expect(card.mock.lastCall?.[0]).toMatchObject({
				status: "running",
				result: { messages: MockACPWaitingResult.messages },
			}),
		);
		expect(bash.mock.lastCall?.[0].result).toBeUndefined();

		// The command ends, so only the journal still has the activity.
		act(() => {
			watch.send(eventOf(8, wait({ user_result })));
			store.upsertDurableMessages(MockBashMessages.slice(2));
		});
		await waitFor(() =>
			expect(card.mock.lastCall?.[0]).toMatchObject({
				status: "completed",
				result: MockACPWaitResult,
			}),
		);
	});

	it("implements a plan", async () => {
		serveSnapshots({
			cursor: 7,
			calls: [
				mockNestedCall(1, {
					tool_id: "builtin:propose_plan",
					input: { path: "/home/coder/PLAN.md" },
					text: JSON.stringify({
						ok: true,
						path: "/home/coder/PLAN.md",
						kind: "plan",
						file_id: "plan-file",
						media_type: "text/markdown",
					}),
				}),
			],
		});
		server.use(
			http.get("*/chats/files/plan-file", () => HttpResponse.text("# Plan")),
		);
		const onImplementPlan = vi.fn();
		renderTimeline(MockBashMessages, "waiting", { onImplementPlan });
		await userEvent.click(
			await screen.findByRole("button", { name: "Implement plan" }),
		);
		expect(onImplementPlan).toHaveBeenCalledOnce();
	});

	it("opens a preview", async () => {
		serveSnapshots({
			cursor: 7,
			calls: [
				mockNestedCall(1, {
					tool_id: "builtin:open_preview",
					input: { title: MockOpenPreviewResult.title, port: "3000" },
					text: JSON.stringify(MockOpenPreviewResult),
				}),
			],
		});
		const onOpenPreview = vi.fn();
		renderTimeline(MockBashMessages, "waiting", {
			onOpenPreview,
			keepsStepsFolded: true,
		});
		await userEvent.click(
			await screen.findByRole("button", { name: "Open preview" }),
		);
		expect(onOpenPreview).toHaveBeenCalledExactlyOnceWith(
			expect.objectContaining({ slug: MockOpenPreviewResult.preview_slug }),
		);
	});

	it("opens a child agent", async () => {
		serveSnapshots({
			cursor: 7,
			calls: [
				mockNestedCall(1, {
					tool_id: "builtin:spawn_agent",
					input: { title: "Review the API", prompt: "Review it." },
					text: '{"chat_id":"child-chat","status":"running"}',
				}),
			],
		});
		const { router } = renderTimeline(MockBashMessages, "waiting");
		await userEvent.click(
			await screen.findByRole("link", { name: "View agent" }),
		);
		expect(router.state.location.pathname).toBe("/agents/child-chat");
	});

	it("stops and resumes a workflow run", async () => {
		serveSnapshots({
			cursor: 7,
			calls: [
				mockNestedCall(1, {
					tool_id: "builtin:run_workflow",
					input: { script: MockChatWorkflowRunDetail.script },
					text: JSON.stringify(MockForkWorkflowStartedResult),
				}),
			],
		});
		const getRun = vi.spyOn(workflowsAPI, "getChatWorkflowRun");
		const openCard = async (status: "running" | "interrupted") => {
			const run = {
				...MockChatWorkflowRunDetail,
				chat_id: MockChat.id,
				status,
				result: undefined,
				finished_at: undefined,
			};
			getRun.mockResolvedValue(run);
			const { queryClient, unmount } = renderTimeline(
				MockBashMessages,
				"waiting",
			);
			seedChatWriteAccess(queryClient, MockChat.id, true);
			await userEvent.click(
				await screen.findByRole("button", { name: /^Started workflow/ }),
			);
			return { run, unmount };
		};

		const { run, unmount } = await openCard("running");
		const stopRun = vi
			.spyOn(workflowsAPI, "stopChatWorkflowRun")
			.mockResolvedValue({ ...run, status: "stopped" });
		await userEvent.click(
			await screen.findByRole("button", { name: "Stop workflow run" }),
		);
		await userEvent.click(screen.getByRole("button", { name: "Stop run" }));
		expect(stopRun).toHaveBeenCalledExactlyOnceWith(
			MockChat.id,
			MockForkWorkflowRunId,
		);
		unmount();

		await openCard("interrupted");
		const onResume = vi.fn();
		const listen = (event: Event) =>
			onResume(forkWorkflowResumeEventForChat(event, MockChat.id));
		window.addEventListener(FORK_WORKFLOW_RESUME_EVENT, listen);
		await userEvent.click(
			await screen.findByRole("button", { name: "Resume run" }),
		);
		window.removeEventListener(FORK_WORKFLOW_RESUME_EVENT, listen);
		expect(onResume).toHaveBeenCalledExactlyOnceWith(
			`Resume workflow run ${MockForkWorkflowRunId}`,
		);
	});
});
