import {
	act,
	render,
	screen,
	waitForElementToBeRemoved,
} from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClientProvider } from "react-query";
import { createMemoryRouter, RouterProvider } from "react-router";
import { expect, it } from "vitest";
import { createForkChatWatch } from "#/api/queries/forkChatWatch";
import type { Chat, ForkChatActivity } from "#/api/typesGenerated";
import {
	MockChat,
	MockForkChatActivityActive,
	MockForkChatActivityNone,
	MockForkChatActivitySubagent,
	MockForkChatActivityWaitsForAnswer,
} from "#/testHelpers/chatEntities";
import { createTestQueryClient } from "#/testHelpers/renderHelpers";
import { ForkActivityBadge } from "./ForkActivityBadge";

const mockWorkingChild: Chat = {
	...MockChat,
	id: "works",
	title: "Check the logs",
	status: "running",
	fork_activity: MockForkChatActivityActive,
};

const mockIdleChild: Chat = {
	...MockChat,
	id: "idle",
	title: "Run the tests",
	fork_activity: MockForkChatActivityNone,
};

it("opens by the live status, follows the activity events and links to a chat", async () => {
	const user = userEvent.setup();
	const queryClient = createTestQueryClient();
	const watch = createForkChatWatch(queryClient);
	const sendEvent = (chat_id: string, activity: ForkChatActivity) =>
		act(() => {
			watch.onEvent({
				kind: "fork_change",
				chat: MockChat,
				fork_change: {
					chat_id,
					root_chat_id: MockChat.id,
					facets: ["activity"],
					activity: [{ chat_id, activity }],
					activity_read_at: "2026-01-01T00:00:00Z",
				},
			});
		});
	const router = createMemoryRouter(
		[
			{
				path: "/agents/:agentId",
				element: (
					<ForkActivityBadge
						chat={{
							...MockChat,
							status: "running",
							fork_activity: MockForkChatActivitySubagent,
						}}
						status="waiting"
						descendants={[mockWorkingChild, mockIdleChild]}
					/>
				),
			},
		],
		{ initialEntries: ["/agents/chat-1?group=status"] },
	);
	render(
		<QueryClientProvider client={queryClient}>
			<RouterProvider router={router} />
		</QueryClientProvider>,
	);
	await user.click(
		screen.getByRole("button", { name: "Waiting for 1 subagent. Show agents" }),
	);
	const working = await screen.findByRole("link", {
		name: "Check the logs Working",
	});

	sendEvent("idle", MockForkChatActivityWaitsForAnswer);
	const asking = await screen.findByRole("link", {
		name: "Run the tests Waiting for your answer",
	});
	const removed = waitForElementToBeRemoved(working);
	sendEvent("works", MockForkChatActivityNone);
	await removed;

	await user.click(asking);
	expect(router.state.location).toMatchObject({
		pathname: "/agents/idle",
		search: "?group=status",
	});
});

it.each([
	{ status: "running", label: "1 subagent is paused" },
	{
		status: "waiting",
		label: "1 subagent is paused. Waiting for 1 subagent",
	},
] as const)("links to a paused subagent of a $status chat", async (test) => {
	const user = userEvent.setup();
	const router = createMemoryRouter(
		[
			{
				path: "/agents/:agentId",
				element: (
					<ForkActivityBadge
						chat={{ ...MockChat, fork_activity: MockForkChatActivitySubagent }}
						status={test.status}
						descendants={[
							mockWorkingChild,
							{
								...MockChat,
								id: "paused",
								title: "Read the logs",
								status: "error",
								last_error: {
									message: "Paused",
									kind: "safety_pause",
									retryable: false,
								},
								fork_activity: MockForkChatActivityActive,
							},
						]}
					/>
				),
			},
		],
		{ initialEntries: ["/agents/chat-1"] },
	);
	render(
		<QueryClientProvider client={createTestQueryClient()}>
			<RouterProvider router={router} />
		</QueryClientProvider>,
	);
	await user.click(
		screen.getByRole("button", { name: `${test.label}. Show agents` }),
	);
	await user.click(
		await screen.findByRole("link", { name: "Read the logs Paused" }),
	);
	expect(router.state.location.pathname).toBe("/agents/paused");
});
