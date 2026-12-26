import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type React from "react";
import { act } from "react";
import { QueryClient, QueryClientProvider } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import { API } from "#/api/api";
import { chatWorkspaceRequestKey } from "#/api/queries/forkWorkspaceRequest";
import type { Experiment } from "#/api/typesGenerated";
import { MockChat } from "#/testHelpers/chatEntities";
import { MockChatWorkspaceRequest } from "#/testHelpers/forkWorkspaceRequest";
import { renderComponent } from "#/testHelpers/renderHelpers";
import { ForkWorkspaceRequestDock } from "./ForkWorkspaceRequestDock";

const dashboard = vi.hoisted(() => ({ experiments: [] as Experiment[] }));
vi.mock("#/modules/dashboard/useDashboard", () => ({
	useDashboard: () => dashboard,
}));

type DockProps = Partial<React.ComponentProps<typeof ForkWorkspaceRequestDock>>;

const renderDock = (
	props: DockProps = {},
	experiments: Experiment[] = ["fork-workspace-reuse"],
) => {
	dashboard.experiments = experiments;
	const queryClient = new QueryClient();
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
});
