import { act, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { Outlet } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ForkDashboardGuideID } from "#/api/typesGenerated";
import {
	MockDefaultOrganization,
	MockPermissions,
} from "#/testHelpers/entities";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import {
	ForkDashboardGuide,
	forkDashboardGuideControlTimeoutMs,
} from "./ForkDashboardGuide";
import { forkDashboardGuides } from "./forkDashboardGuideCatalog";

const setup = ({
	experiments = ["fork-dashboard-guide"],
	guideId,
}: {
	experiments?: string[];
	guideId?: ForkDashboardGuideID;
} = {}) => {
	const requests: { organizationId: unknown; body: unknown }[] = [];
	server.use(
		http.get("/api/v2/experiments", () => HttpResponse.json(experiments)),
		http.post(
			"/api/v2/chats/fork/organizations/:organizationId/dashboard-guide/ask",
			async ({ params, request }) => {
				requests.push({
					organizationId: params.organizationId,
					body: await request.json(),
				});
				return HttpResponse.json({
					answer: "Synthetic answer.",
					guide_id: guideId,
				});
			},
		),
	);
	const { router } = renderWithAuth(
		<>
			<ForkDashboardGuide />
			<Outlet />
		</>,
		{
			children: [
				{ index: true, element: <h1>Home</h1> },
				{
					path: "workspaces",
					element: <button type="button">New workspace</button>,
				},
				{ path: "agents", element: <h1>Agents</h1> },
			],
		},
	);
	return { requests, router };
};

const askQuestion = async (question: string, user = userEvent.setup()) => {
	await user.click(
		await screen.findByRole("button", { name: "Dashboard guide" }),
	);
	await user.type(screen.getByLabelText("How do I..."), question);
	await user.click(screen.getByRole("button", { name: "Ask" }));
	return user;
};

describe("ForkDashboardGuide", () => {
	afterEach(() => {
		vi.useRealTimers();
	});

	it("asks the default organization with the trimmed question", async () => {
		const { requests } = setup();
		await askQuestion("  How do I create a workspace?  ");

		await screen.findByText("Synthetic answer.");
		expect(requests).toEqual([
			{
				organizationId: MockDefaultOrganization.id,
				body: { question: "How do I create a workspace?" },
			},
		]);
	});

	it("opens the guide's page and focuses the real control", async () => {
		const { router } = setup({ guideId: "create_workspace" });
		const user = await askQuestion("How do I create a workspace?");
		await user.click(await screen.findByRole("button", { name: "Show me" }));

		expect(router.state.location.pathname).toBe("/workspaces");
		await waitFor(() =>
			expect(
				screen.getByRole("button", { name: "New workspace" }),
			).toHaveFocus(),
		);
	});

	it("explains a control that is missing after navigation", async () => {
		vi.useFakeTimers({ shouldAdvanceTime: true });
		const { router } = setup({ guideId: "start_chat" });
		const user = await askQuestion(
			"How do I start a chat?",
			userEvent.setup({ advanceTimers: vi.advanceTimersByTime }),
		);
		await user.click(await screen.findByRole("button", { name: "Show me" }));
		await screen.findByText("Looking for the control on this page.");
		act(() => {
			vi.advanceTimersByTime(forkDashboardGuideControlTimeoutMs);
		});

		expect(router.state.location.pathname).toBe("/agents");
		// The status is a live region, so screen readers announce the reason.
		expect(screen.getByRole("status")).toHaveTextContent(
			forkDashboardGuides.start_chat.missingReason,
		);
	});

	it("stays on the page when the control is denied", async () => {
		server.use(
			http.post("/api/v2/authcheck", () =>
				HttpResponse.json({ ...MockPermissions, createWorkspace: false }),
			),
		);
		const { router } = setup({ guideId: "create_workspace" });
		const user = await askQuestion("How do I create a workspace?");
		await user.click(await screen.findByRole("button", { name: "Show me" }));

		expect(router.state.location.pathname).toBe("/");
	});

	it("closes on Escape and returns focus to the trigger", async () => {
		setup();
		const user = userEvent.setup();
		const trigger = await screen.findByRole("button", {
			name: "Dashboard guide",
		});
		await user.click(trigger);
		expect(screen.getByLabelText("How do I...")).toHaveFocus();

		await user.keyboard("{Escape}");

		expect(screen.queryByLabelText("How do I...")).toBeNull();
		expect(trigger).toHaveFocus();
	});

	it("leaves the dashboard unchanged when the experiment is off", async () => {
		const { requests } = setup({ experiments: [] });
		await screen.findByRole("heading", { name: "Home" });

		expect(
			screen.queryByRole("button", { name: "Dashboard guide" }),
		).toBeNull();
		expect(requests).toEqual([]);
	});
});
