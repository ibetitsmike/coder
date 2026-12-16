import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type React from "react";
import { QueryClientProvider } from "react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import * as forkChatScratchApi from "#/api/forkChatScratch";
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
const warningText = /Another active chat uses this workspace/;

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
	return { render };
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
	it("renders nothing and asks nothing while fork-chat-scratch is off", async () => {
		const getActive = mockActiveChats(true);
		const { render } = setup([]);

		const { container } = render({ workspaceId: firstWorkspaceId });

		await new Promise((resolve) => setTimeout(resolve, 0));
		expect(getActive).not.toHaveBeenCalled();
		expect(container).toBeEmptyDOMElement();
	});

	it("warns a new chat that picks a workspace with another active chat", async () => {
		const getActive = mockActiveChats(true);
		const { render } = setup();

		render({ workspaceId: firstWorkspaceId });

		expect(await screen.findByText(warningText)).toBeInTheDocument();
		expect(getActive).toHaveBeenCalledWith(
			firstWorkspaceId,
			undefined,
			expect.anything(),
		);
		expect(screen.getByRole("status").textContent).not.toContain(
			firstWorkspaceId,
		);
	});

	it("stays quiet when no other chat is active on the workspace", async () => {
		const getActive = mockActiveChats(false);
		const { render } = setup();

		render({ workspaceId: firstWorkspaceId });

		await waitFor(() => expect(getActive).toHaveBeenCalled());
		expect(screen.queryByText(warningText)).not.toBeInTheDocument();
	});

	it("does not check a new chat without a workspace", async () => {
		const getActive = mockActiveChats(true);
		const { render } = setup();

		render({ workspaceId: null });

		await new Promise((resolve) => setTimeout(resolve, 0));
		expect(getActive).not.toHaveBeenCalled();
	});

	it("warns an existing chat only after it attaches another workspace", async () => {
		const getActive = mockActiveChats(true);
		const { render } = setup();

		const { rerender } = render({ chatId, workspaceId: firstWorkspaceId });
		await new Promise((resolve) => setTimeout(resolve, 0));
		expect(getActive).not.toHaveBeenCalled();
		expect(screen.queryByText(warningText)).not.toBeInTheDocument();

		rerender({ chatId, workspaceId: secondWorkspaceId });

		expect(await screen.findByText(warningText)).toBeInTheDocument();
		expect(getActive).toHaveBeenCalledWith(
			secondWorkspaceId,
			chatId,
			expect.anything(),
		);
	});

	it("stays quiet when an existing chat attaches a workspace only it uses", async () => {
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
		expect(screen.queryByText(warningText)).not.toBeInTheDocument();
	});

	it("hides on dismiss for that workspace only and stores nothing", async () => {
		mockActiveChats(true);
		const user = userEvent.setup();
		const { render } = setup();

		const { rerender } = render({ workspaceId: firstWorkspaceId });
		await user.click(
			await screen.findByRole("button", {
				name: "Dismiss shared workspace warning",
			}),
		);
		expect(screen.queryByText(warningText)).not.toBeInTheDocument();
		expect(localStorage.length).toBe(0);

		rerender({ workspaceId: secondWorkspaceId });
		expect(await screen.findByText(warningText)).toBeInTheDocument();
	});

	it("remembers Don't show again in its own storage key", async () => {
		const getActive = mockActiveChats(true);
		const user = userEvent.setup();
		const { render } = setup();

		const first = render({ workspaceId: firstWorkspaceId });
		await user.click(
			await screen.findByRole("button", { name: "Don't show again" }),
		);
		expect(screen.queryByText(warningText)).not.toBeInTheDocument();
		expect(localStorage.length).toBe(1);
		expect(localStorage.getItem(forkSharedWorkspaceWarningStorageKey)).toBe(
			"true",
		);
		first.unmount();

		getActive.mockClear();
		render({ workspaceId: secondWorkspaceId });
		await new Promise((resolve) => setTimeout(resolve, 0));
		expect(getActive).not.toHaveBeenCalled();
		expect(screen.queryByText(warningText)).not.toBeInTheDocument();
	});
});
