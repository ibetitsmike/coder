import { renderHook } from "@testing-library/react";
import { QueryClient, QueryClientProvider, QueryObserver } from "react-query";
import { describe, expect, it, vi } from "vitest";
import { API } from "#/api/api";
import {
	applyChatArchiveStateToCaches,
	chat,
	chatSearch,
	infiniteChats,
	projectChats,
} from "#/api/queries/chats";
import {
	forkChatActivitiesKey,
	forkChatActivity,
} from "#/api/queries/forkChatActivity";
import { createForkChatWatch } from "#/api/queries/forkChatWatch";
import type { Chat, ForkChatActivity } from "#/api/typesGenerated";
import {
	MockChat,
	MockForkChatActivityCommand,
	MockForkChatActivityNone,
	MockForkChatActivityQuestion,
	MockForkChatActivitySubagent,
	MockForkChatActivityWaitsForAnswer,
} from "#/testHelpers/chatEntities";
import { useForkActivityStatus } from "./forkActivityStatus";

const mockTwoSubagents = {
	...MockForkChatActivitySubagent,
	active_subagents: 2,
};
const mockTwoCommands = {
	...MockForkChatActivityCommand,
	background_commands: 2,
};
const mockIdleChat: Chat = {
	...MockChat,
	last_turn_summary: "Fixed the tests",
	fork_activity: MockForkChatActivityCommand,
};

const setup = () => {
	const queryClient = new QueryClient({
		defaultOptions: { queries: { retry: false } },
	});
	const watch = createForkChatWatch(queryClient);
	return {
		queryClient,
		watch,
		shown: (id = "chat-1") =>
			new QueryObserver(queryClient, forkChatActivity(id)).getCurrentResult()
				.data,
		/** Renders the label of the cached chat-1. */
		label: (overrides?: Partial<Chat>) => {
			const cached = queryClient.getQueryData(chat("chat-1").queryKey);
			return renderHook(
				() => useForkActivityStatus({ ...MockChat, ...cached, ...overrides }),
				{
					wrapper: ({ children }) => (
						<QueryClientProvider client={queryClient}>
							{children}
						</QueryClientProvider>
					),
				},
			).result.current?.label;
		},
		/** seconds is the server's read time. */
		sendEvent: (activity: ForkChatActivity, seconds = "05", id = "chat-1") =>
			watch.onEvent({
				kind: "fork_change",
				chat: MockChat,
				fork_change: {
					chat_id: id,
					root_chat_id: id,
					facets: ["activity"],
					activity: [{ chat_id: id, activity }],
					activity_read_at: `2026-01-01T00:00:${seconds}Z`,
				},
			}),
		/** Starts a GET of chat-1 and returns the function that answers it. */
		startGet: () => {
			const { promise, resolve } = Promise.withResolvers<Chat>();
			vi.spyOn(API.experimental, "getChat").mockReturnValueOnce(promise);
			const request = queryClient.fetchQuery(chat("chat-1"));
			return (activity?: ForkChatActivity) => {
				resolve({ ...mockIdleChat, fork_activity: activity });
				return request;
			};
		},
	};
};

describe("fork chat activity", () => {
	it.each([
		{
			name: "before",
			steps: ["event", "start", "respond"],
			want: MockForkChatActivityCommand,
		},
		{
			name: "during",
			steps: ["start", "event", "respond"],
			want: MockForkChatActivitySubagent,
		},
		{
			name: "after",
			steps: ["start", "respond", "event"],
			want: MockForkChatActivitySubagent,
		},
	])(
		"orders an event that arrives $name a request",
		async ({ steps, want }) => {
			const { sendEvent, startGet, shown } = setup();
			let respond: ReturnType<typeof startGet> | undefined;
			for (const step of steps) {
				if (step === "event") sendEvent(MockForkChatActivitySubagent);
				if (step === "start") respond = startGet();
				if (step === "respond") await respond?.(MockForkChatActivityCommand);
			}
			expect(shown()).toEqual(want);
		},
	);

	it("drops an event that was read before the last one", async () => {
		const { sendEvent, startGet, shown } = setup();
		sendEvent(MockForkChatActivitySubagent, "05.1234");
		sendEvent(mockTwoSubagents, "05.12");
		expect(shown()).toEqual(MockForkChatActivitySubagent);
		await startGet()(MockForkChatActivityCommand);
		sendEvent(mockTwoSubagents, "05.12");
		expect(shown()).toEqual(MockForkChatActivityCommand);
	});

	it("keeps the response of the request that started last", async () => {
		const { queryClient, startGet, shown } = setup();
		const { promise, resolve } = Promise.withResolvers<Chat[]>();
		vi.spyOn(API.experimental, "getChats").mockReturnValueOnce(promise);
		const listRequest = queryClient.fetchInfiniteQuery(infiniteChats());
		await startGet()(MockForkChatActivityCommand);
		resolve([{ ...mockIdleChat, fork_activity: mockTwoCommands }]);
		await listRequest;
		expect(shown()).toEqual(MockForkChatActivityCommand);
	});

	it("keeps the value on a reconnect and without the field until a response has zero counts", async () => {
		const { watch, sendEvent, startGet, shown } = setup();
		await startGet()(MockForkChatActivityCommand);
		const respondLate = startGet();
		sendEvent(MockForkChatActivitySubagent);
		watch.onOpen();
		await respondLate(mockTwoCommands);
		expect(shown()).toEqual(MockForkChatActivitySubagent);
		await startGet()(undefined);
		expect(shown()).toEqual(MockForkChatActivitySubagent);
		await startGet()(MockForkChatActivityNone);
		expect(shown()).toEqual(MockForkChatActivityNone);
		// The new stream orders its events anew.
		sendEvent(mockTwoSubagents, "01");
		expect(shown()).toEqual(mockTwoSubagents);
	});

	it("covers every page, child rows and shared chats, and drops chats that left the cache", async () => {
		const { queryClient, watch, sendEvent, startGet, shown } = setup();
		const fullPage = Array.from({ length: 50 }, (_, i) => ({
			...mockIdleChat,
			id: `first-${i}`,
		}));
		const child = { ...mockIdleChat, fork_activity: mockTwoCommands };
		const getChats = vi.spyOn(API.experimental, "getChats").mockReset();
		for (const page of [
			fullPage,
			[{ ...mockIdleChat, id: "root", children: [child] }],
			[{ ...mockIdleChat, id: "shared" }],
			[{ ...mockIdleChat, id: "in-project" }],
			[{ ...mockIdleChat, id: "found" }],
		]) {
			getChats.mockResolvedValueOnce(page);
		}
		await queryClient.fetchInfiniteQuery({ ...infiniteChats(), pages: 2 });
		await queryClient.fetchInfiniteQuery(
			infiniteChats({ sources: ["shared_with_me"] }),
		);
		await queryClient.fetchInfiniteQuery(projectChats("project-1"));
		await queryClient.fetchQuery(chatSearch({ q: "found" }));
		expect(shown()).toEqual(mockTwoCommands);
		await startGet()(MockForkChatActivityCommand);
		sendEvent(MockForkChatActivitySubagent, "05", "gone");

		watch.onOpen();
		const ids = ["first-49", "root", "chat-1", "shared", "in-project", "found"];
		expect(ids.map(shown)).toEqual(ids.map(() => MockForkChatActivityCommand));
		expect(shown("gone")).toBeUndefined();
		expect(getChats).toHaveBeenCalledTimes(5);
	});

	it("labels only an idle chat and gives way to its summary without a request", async () => {
		const { queryClient, sendEvent, startGet, label } = setup();
		await startGet()(MockForkChatActivityCommand);
		expect(label()).toBe("Waiting for 1 command");
		for (const status of ["running", "paused", "error"] as const) {
			expect(label({ status })).toBeUndefined();
		}
		applyChatArchiveStateToCaches(queryClient, "chat-1", true);
		expect(label()).toBeUndefined();
		applyChatArchiveStateToCaches(queryClient, "chat-1", false);
		await startGet()(MockForkChatActivitySubagent);
		expect(label()).toBe("Waiting for 1 subagent");

		const getChat = vi.spyOn(API.experimental, "getChat").mockClear();
		sendEvent(MockForkChatActivityWaitsForAnswer);
		expect(label()).toBe("Waiting for your answer");
		sendEvent({
			...MockForkChatActivityQuestion,
			waits_for_answer: true,
			active_subagents: 2,
			background_commands: 2,
		});
		expect(label()).toBe(
			"Waiting for 2 answers from you, 2 subagents, and 2 commands",
		);
		sendEvent(MockForkChatActivityNone);
		expect(label()).toBeUndefined();
		expect(
			queryClient.getQueryData(chat("chat-1").queryKey)?.last_turn_summary,
		).toBe("Fixed the tests");
		expect(getChat).not.toHaveBeenCalled();
	});

	it("stores nothing when the server sends no activity", async () => {
		const { queryClient, watch, startGet } = setup();
		await startGet()();
		watch.onOpen();
		expect(queryClient.getQueryData(forkChatActivitiesKey)).toBeUndefined();
	});
});
