import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type React from "react";
import { act } from "react";
import { QueryClient, QueryClientProvider } from "react-query";
import { defaultUrlTransform } from "streamdown";
import { afterEach, describe, expect, it, vi } from "vitest";
import { API } from "#/api/api";
import { createForkChatWatch } from "#/api/queries/forkChatWatch";
import { chatWorkspaceRequestKey } from "#/api/queries/forkWorkspaceRequest";
import type { ChatWorkspaceRequest, Experiment } from "#/api/typesGenerated";
import { MockChat } from "#/testHelpers/chatEntities";
import { MockChatWorkspaceRequest } from "#/testHelpers/forkWorkspaceRequest";
import {
	createPreferenceSeededQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import { MessageScroller } from "#/vendor/message-scroller";
import { createChatStore } from "./ChatConversation/chatStore";
import { ChatPageTimeline } from "./ChatPageContent";
import { ForkWorkspaceRequestDock } from "./ForkWorkspaceRequestDock";

const dashboard = vi.hoisted((): { experiments: Experiment[] } => ({
	experiments: [],
}));
vi.mock("#/modules/dashboard/useDashboard", () => ({
	useDashboard: () => dashboard,
}));

type DockProps = Partial<React.ComponentProps<typeof ForkWorkspaceRequestDock>>;

const renderDock = (
	props: DockProps = {},
	experiments: Experiment[] = ["fork-workspace-reuse"],
) => {
	dashboard.experiments = experiments;
	const queryClient = new QueryClient({
		defaultOptions: { queries: { retry: false } },
	});
	const dock = (nextProps: DockProps) => (
		<QueryClientProvider client={queryClient}>
			<ForkWorkspaceRequestDock
				chat={MockChat}
				chatStatus="waiting"
				isReadOnly={false}
				canAnswer
				{...nextProps}
			/>
		</QueryClientProvider>
	);
	const { rerender } = renderComponent(dock(props));
	return { queryClient, update: (next: DockProps) => rerender(dock(next)) };
};

const requestPath = `/api/v2/chats/fork/${MockChat.id}/workspace-request`;

const spyOnRequests = () => ({
	get: vi
		.spyOn(API.getAxiosInstance(), "get")
		.mockResolvedValue({ data: MockChatWorkspaceRequest }),
	post: vi.spyOn(API.getAxiosInstance(), "post").mockResolvedValue({}),
});

afterEach(() => {
	vi.restoreAllMocks();
});

describe("ForkWorkspaceRequestDock", () => {
	it.each<{ name: string; props?: DockProps; experiments?: Experiment[] }>([
		{ name: "fork-workspace-reuse is off", experiments: [] },
		{
			name: "the chat is a child",
			props: { chat: { id: MockChat.id, parent_chat_id: "parent-chat" } },
		},
		{ name: "the chat is read-only", props: { isReadOnly: true } },
		{ name: "the chat runs", props: { chatStatus: "running" } },
	])("does not load a request when $name", ({ props, experiments }) => {
		const { queryClient } = renderDock(props, experiments);

		expect(
			queryClient.getQueryState(chatWorkspaceRequestKey(MockChat.id)),
		).toBeUndefined();
	});

	it.each([
		{ name: "Approve", approve: true },
		{ name: "Decline", approve: false },
	])("sends one answer for two clicks on $name", async ({ name, approve }) => {
		const { get, post } = spyOnRequests();
		renderDock();
		const button = await screen.findByRole("button", { name });

		// Both clicks come before React renders the button as disabled.
		act(() => {
			button.click();
			button.click();
		});

		// The settled answer loads the request again.
		await waitFor(() => expect(get).toHaveBeenCalledTimes(2));
		expect(get).toHaveBeenLastCalledWith(requestPath, expect.anything());
		const { tool_call_id } = MockChatWorkspaceRequest;
		expect(post.mock.calls).toEqual([
			[`${requestPath}/answer`, { tool_call_id, approve }],
		]);
	});

	it("sends nothing while the page takes no answer", async () => {
		const { post } = spyOnRequests();
		const user = userEvent.setup();
		renderDock({ canAnswer: false });

		await user.click(await screen.findByRole("button", { name: "Approve" }));
		await user.click(screen.getByRole("button", { name: "Decline" }));

		expect(post).not.toHaveBeenCalled();
	});

	it("loads the request again each time the chat waits", async () => {
		const { get } = spyOnRequests();
		const { queryClient, update } = renderDock();
		const loaded = () =>
			queryClient.getQueryData(chatWorkspaceRequestKey(MockChat.id));
		await waitFor(() => expect(loaded()).toEqual(MockChatWorkspaceRequest));

		update({ chatStatus: "running" });
		await waitFor(() => expect(loaded()).toBeUndefined());
		update({ chatStatus: "waiting" });

		await waitFor(() => expect(get).toHaveBeenCalledTimes(2));
	});

	it.each<{
		name: string;
		before?: ChatWorkspaceRequest;
		after?: ChatWorkspaceRequest;
		notify: (watch: ReturnType<typeof createForkChatWatch>) => void;
	}>([
		{
			name: "a questions event",
			after: MockChatWorkspaceRequest,
			notify: (watch) =>
				watch.onEvent({
					kind: "fork_change",
					chat: MockChat,
					fork_change: {
						chat_id: MockChat.id,
						root_chat_id: MockChat.id,
						facets: ["questions"],
					},
				}),
		},
		{
			name: "a status event, such as an answer in another tab",
			before: MockChatWorkspaceRequest,
			notify: (watch) =>
				watch.onEvent({ kind: "status_change", chat: MockChat }),
		},
		{
			name: "a reconnect",
			after: MockChatWorkspaceRequest,
			notify: (watch) => watch.onOpen(),
		},
	])("loads the request again after $name", async (testCase) => {
		const { before = null, after = null, notify } = testCase;
		const { get } = spyOnRequests();
		get
			.mockResolvedValueOnce({ data: before })
			.mockResolvedValue({ data: after });
		const { queryClient } = renderDock();
		const loaded = () =>
			queryClient.getQueryData(chatWorkspaceRequestKey(MockChat.id));
		await waitFor(() => expect(loaded()).toEqual(before));
		const watch = createForkChatWatch(queryClient);

		notify(watch);

		await waitFor(() => expect(loaded()).toEqual(after));
		watch.dispose();
	});

	it("keeps the request when a refresh fails, and Retry loads it again", async () => {
		const { get, post } = spyOnRequests();
		const user = userEvent.setup();
		const { queryClient } = renderDock();
		const query = () =>
			queryClient.getQueryState(chatWorkspaceRequestKey(MockChat.id));
		await waitFor(() => expect(query()?.status).toBe("success"));
		get.mockRejectedValue(new Error("offline"));

		await user.click(await screen.findByRole("button", { name: "Decline" }));
		await waitFor(() => expect(query()?.status).toBe("error"));
		await user.click(await screen.findByRole("button", { name: "Approve" }));
		await waitFor(() => expect(get).toHaveBeenCalledTimes(3));

		expect(query()?.data).toEqual(MockChatWorkspaceRequest);
		expect(post).toHaveBeenCalledTimes(2);

		get.mockResolvedValue({ data: MockChatWorkspaceRequest });
		await user.click(await screen.findByRole("button", { name: "Retry" }));

		await waitFor(() => expect(query()?.status).toBe("success"));
		expect(get).toHaveBeenCalledTimes(4);
	});

	it.each([
		{ name: "sends nothing during a history edit", editing: 1, answers: 0 },
		{ name: "answers outside a history edit", editing: null, answers: 1 },
	])("$name", async ({ editing, answers }) => {
		const { post } = spyOnRequests();
		const user = userEvent.setup();
		dashboard.experiments = ["fork-workspace-reuse"];
		const store = createChatStore();
		store.applyServerChatStatus("waiting");
		renderComponent(
			<QueryClientProvider client={createPreferenceSeededQueryClient()}>
				<MessageScroller.Provider autoScroll defaultScrollPosition="end">
					<ChatPageTimeline
						chat={MockChat}
						organizationId="organization-id"
						store={store}
						persistedError={undefined}
						hasMoreMessages={false}
						isFetchingMoreMessages={false}
						hasFetchMoreError={false}
						onFetchMoreMessages={async () => {}}
						urlTransform={defaultUrlTransform}
						mcpServers={[]}
						onSendAskUserQuestionResponse={vi.fn()}
						editingMessageId={editing}
						isReadOnly={false}
					/>
				</MessageScroller.Provider>
			</QueryClientProvider>,
		);

		await user.click(await screen.findByRole("button", { name: "Approve" }));

		expect(post).toHaveBeenCalledTimes(answers);
	});
});
