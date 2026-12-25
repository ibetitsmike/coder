// This file is fork code: tests for the fork-chat-recall experiment's settings
// page.

import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { API } from "#/api/api";
import * as recallApi from "#/api/forkChatRecall";
import type { Experiment, ForkChatRecallChat } from "#/api/typesGenerated";
import { toast } from "#/components/Toaster/toast";
import {
	MockDefaultOrganization,
	MockOrganization2,
	MockUserMember,
} from "#/testHelpers/entities";
import {
	MockForkChatRecallChat,
	MockForkChatRecallExcerpt,
	MockRemovedForkChatRecallChat,
} from "#/testHelpers/forkChatRecall";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import ForkChatRecallPage from "./ForkChatRecallPage";

const orgId = MockDefaultOrganization.id;
const { chat_id: chatId, title } = MockForkChatRecallChat;

type RenderPageOptions = {
	experiments?: Experiment[];
	chats?: ForkChatRecallChat[];
	route?: string;
};

const renderPage = ({
	experiments = ["fork-chat-recall"],
	chats = [MockForkChatRecallChat],
	route = "/agents/settings/recall",
}: RenderPageOptions = {}) => {
	vi.spyOn(API, "getExperiments").mockResolvedValue(experiments);
	vi.spyOn(API, "getAuthenticatedUser").mockResolvedValue({
		...MockUserMember,
		organization_ids: [orgId, MockOrganization2.id],
	});
	vi.spyOn(API, "getOrganizations").mockResolvedValue([
		MockDefaultOrganization,
		MockOrganization2,
	]);
	const getChats = vi
		.spyOn(recallApi, "getChatRecallChats")
		.mockResolvedValue({ enabled: true, count: 60, chats });
	const getExcerpts = vi
		.spyOn(recallApi, "getChatRecallExcerpts")
		.mockImplementation(async (_, { limit, offset }) =>
			Array.from({ length: offset === 0 ? limit : 1 }, (_, index) => ({
				...MockForkChatRecallExcerpt,
				id: offset + index,
			})),
		);
	const update = vi
		.spyOn(recallApi, "updateChatRecallChat")
		.mockResolvedValue();
	const { router } = renderWithAuth(<ForkChatRecallPage />, {
		path: "/agents/settings/recall",
		route,
		extraRoutes: [{ path: "/agents/settings", element: <div /> }],
	});
	return { getChats, getExcerpts, update, router };
};

const openRemoveDialog = async () => {
	const user = userEvent.setup();
	await user.click(
		await screen.findByRole("button", { name: `Remove ${title}` }),
	);
	const dialog = within(await screen.findByRole("dialog"));
	return () => user.click(dialog.getByRole("button", { name: "Remove" }));
};

afterEach(() => {
	vi.restoreAllMocks();
});

describe("ForkChatRecallPage", () => {
	it("redirects and makes no request with the experiment off", async () => {
		const { router, getChats } = renderPage({ experiments: [] });
		await waitFor(() =>
			expect(router.state.location.pathname).toBe("/agents/settings"),
		);
		expect(getChats).not.toHaveBeenCalled();
	});

	it("removes a chat after a confirmation and reloads the list", async () => {
		const { update, getChats } = renderPage();
		const confirm = await openRemoveDialog();
		expect(update).not.toHaveBeenCalled();
		const requests = getChats.mock.calls.length;
		await confirm();

		await waitFor(() =>
			expect(update).toHaveBeenCalledWith(chatId, { removed: true }),
		);
		await waitFor(() =>
			expect(getChats.mock.calls.length).toBeGreaterThan(requests),
		);
	});

	it("shows a toast and lets the user try again when a removal fails", async () => {
		const { update } = renderPage();
		update.mockRejectedValueOnce(new Error("boom"));
		const toastError = vi.spyOn(toast, "error");
		const confirm = await openRemoveDialog();
		await confirm();
		await waitFor(() => expect(toastError).toHaveBeenCalled());
		await confirm();
		await waitFor(() => expect(update).toHaveBeenCalledTimes(2));
	});

	it("adds a removed chat back", async () => {
		const { update } = renderPage({
			chats: [MockRemovedForkChatRecallChat],
		});
		const user = userEvent.setup();
		await user.click(
			await screen.findByRole("button", {
				name: `Add back ${MockRemovedForkChatRecallChat.title}`,
			}),
		);
		await waitFor(() =>
			expect(update).toHaveBeenCalledWith(
				MockRemovedForkChatRecallChat.chat_id,
				{ removed: false },
			),
		);
	});

	it("loads the excerpts of a chat page by page", async () => {
		const { getExcerpts } = renderPage();
		const user = userEvent.setup();
		await user.click(
			await screen.findByRole("button", { name: `12 excerpts of ${title}` }),
		);
		await user.click(await screen.findByRole("button", { name: "Show more" }));
		await waitFor(() =>
			expect(getExcerpts.mock.calls.map(([id, page]) => [id, page])).toEqual([
				[chatId, { limit: 25, offset: 0 }],
				[chatId, { limit: 25, offset: 25 }],
			]),
		);
	});

	it("starts at the first page of another organization", async () => {
		const { getChats, router } = renderPage({
			route: "/agents/settings/recall?page=2",
		});
		await waitFor(() =>
			expect(getChats).toHaveBeenCalledWith(
				orgId,
				{ limit: 25, offset: 25 },
				expect.anything(),
			),
		);
		const user = userEvent.setup();
		await user.click(
			await screen.findByRole("combobox", {
				name: new RegExp(MockDefaultOrganization.display_name),
			}),
		);
		await user.click(
			await screen.findByRole("option", {
				name: new RegExp(MockOrganization2.display_name),
			}),
		);
		await waitFor(() =>
			expect(router.state.location.search).toBe(
				`?org=${MockOrganization2.name}`,
			),
		);
		await waitFor(() =>
			expect(getChats).toHaveBeenCalledWith(
				MockOrganization2.id,
				{ limit: 25, offset: 0 },
				expect.anything(),
			),
		);
	});
});
