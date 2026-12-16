import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type React from "react";
import { QueryClientProvider } from "react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import * as forkChatScratchApi from "#/api/forkChatScratch";
import { forkWorkspaceActiveChats } from "#/api/queries/forkChatScratch";
import type { Experiment } from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import {
	createTestQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import {
	ForkSharedWorkspaceWarning,
	forkSharedWorkspaceWarningStorageKey,
} from "./ForkSharedWorkspaceWarning";

const chatId = "11111111-1111-4111-8111-111111111111";
const firstWorkspaceId = "22222222-2222-4222-8222-222222222222";
const secondWorkspaceId = "33333333-3333-4333-8333-333333333333";

const setup = (experiments: Experiment[] = ["fork-chat-scratch"]) => {
	const queryClient = createTestQueryClient();
	const wrap = (node: React.ReactNode) => (
		<QueryClientProvider client={queryClient}>
			<DashboardContext.Provider
				value={{
					entitlements: MockEntitlements,
					experiments,
					appearance: MockAppearanceConfig,
					buildInfo: MockBuildInfo,
					organizations: [MockDefaultOrganization],
					showOrganizations: false,
					canViewOrganizationSettings: false,
				}}
			>
				{node}
			</DashboardContext.Provider>
		</QueryClientProvider>
	);
	const render = (props: { chatId?: string; workspaceId?: string | null }) => {
		const result = renderComponent(
			wrap(<ForkSharedWorkspaceWarning {...props} />),
		);
		return {
			...result,
			rerender: (next: typeof props) =>
				result.rerender(wrap(<ForkSharedWorkspaceWarning {...next} />)),
		};
	};
	return { render, queryClient };
};

const mockActiveChats = (otherActive: boolean) =>
	vi
		.spyOn(forkChatScratchApi, "getForkWorkspaceActiveChats")
		.mockResolvedValue({ other_active_chats: otherActive });

beforeEach(() => {
	localStorage.clear();
});

afterEach(() => {
	vi.restoreAllMocks();
	localStorage.clear();
});

describe("ForkSharedWorkspaceWarning", () => {
	it("asks nothing while fork-chat-scratch is off", async () => {
		const getActive = mockActiveChats(true);
		const { render } = setup([]);

		render({ workspaceId: firstWorkspaceId });

		await new Promise((resolve) => setTimeout(resolve, 0));
		expect(getActive).not.toHaveBeenCalled();
	});

	it("checks the workspace a new chat picks", async () => {
		const getActive = mockActiveChats(true);
		const { render } = setup();

		render({ workspaceId: firstWorkspaceId });

		await waitFor(() =>
			expect(getActive).toHaveBeenCalledWith(
				firstWorkspaceId,
				undefined,
				expect.anything(),
			),
		);
	});

	it("does not check a new chat without a workspace", async () => {
		const getActive = mockActiveChats(true);
		const { render } = setup();

		render({ workspaceId: null });

		await new Promise((resolve) => setTimeout(resolve, 0));
		expect(getActive).not.toHaveBeenCalled();
	});

	it("checks an existing chat only after it attaches another workspace", async () => {
		const getActive = mockActiveChats(true);
		const { render } = setup();

		const { rerender } = render({ chatId, workspaceId: firstWorkspaceId });
		await new Promise((resolve) => setTimeout(resolve, 0));
		expect(getActive).not.toHaveBeenCalled();

		rerender({ chatId, workspaceId: secondWorkspaceId });

		await waitFor(() =>
			expect(getActive).toHaveBeenCalledWith(
				secondWorkspaceId,
				chatId,
				expect.anything(),
			),
		);
	});

	it("checks the original workspace when an existing chat returns to it", async () => {
		const getActive = mockActiveChats(false);
		const { render } = setup();

		const { rerender } = render({ chatId, workspaceId: firstWorkspaceId });
		rerender({ chatId, workspaceId: null });
		rerender({ chatId, workspaceId: firstWorkspaceId });

		await waitFor(() =>
			expect(getActive).toHaveBeenCalledWith(
				firstWorkspaceId,
				chatId,
				expect.anything(),
			),
		);
	});

	it("checks a workspace an existing chat attaches after starting without one", async () => {
		const getActive = mockActiveChats(false);
		const { render } = setup();

		const { rerender } = render({ chatId, workspaceId: null });
		rerender({ chatId, workspaceId: firstWorkspaceId });

		await waitFor(() =>
			expect(getActive).toHaveBeenCalledWith(
				firstWorkspaceId,
				chatId,
				expect.anything(),
			),
		);
	});

	it("dismisses for that workspace only and stores nothing", async () => {
		const getActive = mockActiveChats(true);
		const user = userEvent.setup();
		const { render } = setup();

		const { rerender } = render({ workspaceId: firstWorkspaceId });
		await user.click(
			await screen.findByRole("button", {
				name: "Dismiss shared workspace warning",
			}),
		);
		expect(localStorage.length).toBe(0);

		rerender({ workspaceId: secondWorkspaceId });
		await waitFor(() =>
			expect(getActive).toHaveBeenCalledWith(
				secondWorkspaceId,
				undefined,
				expect.anything(),
			),
		);

		getActive.mockClear();
		rerender({ workspaceId: firstWorkspaceId });
		await new Promise((resolve) => setTimeout(resolve, 0));
		expect(getActive).not.toHaveBeenCalled();
	});

	it("remembers Don't show again in its own storage key", async () => {
		const getActive = mockActiveChats(true);
		const user = userEvent.setup();
		const { render } = setup();

		const first = render({ workspaceId: firstWorkspaceId });
		await user.click(
			await screen.findByRole("button", { name: "Don't show again" }),
		);
		expect(localStorage.length).toBe(1);
		expect(localStorage.getItem(forkSharedWorkspaceWarningStorageKey)).toBe(
			"true",
		);
		first.unmount();

		getActive.mockClear();
		render({ workspaceId: secondWorkspaceId });
		await new Promise((resolve) => setTimeout(resolve, 0));
		expect(getActive).not.toHaveBeenCalled();
	});

	it("reports the first check while it is pending", async () => {
		let resolveCheck: (value: { other_active_chats: boolean }) => void =
			() => {};
		vi.spyOn(forkChatScratchApi, "getForkWorkspaceActiveChats").mockReturnValue(
			new Promise((resolve) => {
				resolveCheck = resolve;
			}),
		);
		const { render } = setup();

		render({ workspaceId: firstWorkspaceId });
		expect(await screen.findByRole("status")).toHaveTextContent(
			"Checking whether another active chat uses this workspace.",
		);

		resolveCheck({ other_active_chats: true });
		await waitFor(() =>
			expect(screen.getByRole("status")).toHaveTextContent(
				"Another active chat uses this workspace.",
			),
		);
	});

	it("retries a failed check", async () => {
		const getActive = vi
			.spyOn(forkChatScratchApi, "getForkWorkspaceActiveChats")
			.mockRejectedValueOnce(new Error("network"))
			.mockResolvedValue({ other_active_chats: false });
		const user = userEvent.setup();
		const { render } = setup();

		render({ workspaceId: firstWorkspaceId });
		await user.click(await screen.findByRole("button", { name: "Retry" }));

		await waitFor(() => expect(getActive).toHaveBeenCalledTimes(2));
		expect(getActive).toHaveBeenLastCalledWith(
			firstWorkspaceId,
			undefined,
			expect.anything(),
		);
	});

	it("offers Retry when a recheck fails over a cached result", async () => {
		const getActive = mockActiveChats(false);
		const user = userEvent.setup();
		const { render, queryClient } = setup();
		// Keep results cached between checks, as the production client does.
		queryClient.setDefaultOptions({
			queries: {
				...queryClient.getDefaultOptions().queries,
				gcTime: Number.POSITIVE_INFINITY,
			},
		});

		const { rerender } = render({ workspaceId: firstWorkspaceId });
		await waitFor(() =>
			expect(
				queryClient.getQueryData(
					forkWorkspaceActiveChats(firstWorkspaceId, undefined).queryKey,
				),
			).toEqual({ other_active_chats: false }),
		);
		rerender({ workspaceId: secondWorkspaceId });
		await waitFor(() => expect(getActive).toHaveBeenCalledTimes(2));

		getActive.mockRejectedValueOnce(new Error("network"));
		rerender({ workspaceId: firstWorkspaceId });
		await user.click(await screen.findByRole("button", { name: "Retry" }));

		await waitFor(() => expect(getActive).toHaveBeenCalledTimes(4));
		expect(getActive).toHaveBeenLastCalledWith(
			firstWorkspaceId,
			undefined,
			expect.anything(),
		);
	});
});
