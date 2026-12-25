import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { Outlet } from "react-router";
import { describe, expect, it } from "vitest";
import type { ForkDashboardGuideID } from "#/api/typesGenerated";
import {
	DropdownMenu,
	DropdownMenuContent,
	DropdownMenuTrigger,
} from "#/components/DropdownMenu/DropdownMenu";
import { UserSidebarFooter } from "#/pages/AgentsPage/components/ChatsSidebar/chats/UserSidebarFooter";
import {
	MockDefaultOrganization,
	MockPermissions,
} from "#/testHelpers/entities";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import { ForkDashboardGuideMenuItem } from "./ForkDashboardGuide";

const setup = ({
	guideId,
	pending,
	route = "/",
}: {
	guideId?: ForkDashboardGuideID;
	pending?: Promise<void>;
	route?: string;
} = {}) => {
	const requests: { organizationId: unknown; body: unknown }[] = [];
	server.use(
		http.get("/api/v2/experiments", () =>
			HttpResponse.json(["fork-dashboard-guide"]),
		),
		http.post(
			"/api/v2/chats/fork/organizations/:organizationId/dashboard-guide/ask",
			async ({ params, request }) => {
				requests.push({
					organizationId: params.organizationId,
					body: await request.json(),
				});
				await pending;
				return HttpResponse.json({
					answer: "Synthetic answer.",
					guide_id: guideId,
				});
			},
		),
	);
	// RequireAuth mounts the guide. The first route stands in for the
	// dashboard layout, and Agents sits outside it, as in router.tsx.
	const { router } = renderWithAuth(
		<>
			<DropdownMenu>
				<DropdownMenuTrigger>User menu</DropdownMenuTrigger>
				<DropdownMenuContent>
					<ForkDashboardGuideMenuItem />
				</DropdownMenuContent>
			</DropdownMenu>
			<Outlet />
		</>,
		{
			route,
			children: [
				{ index: true, element: <h1>Home</h1> },
				{
					path: "workspaces",
					element: <button type="button">New workspace</button>,
				},
			],
			extraRoutes: [
				{
					path: "/agents",
					element: (
						<>
							<UserSidebarFooter />
							<textarea aria-label="Chat message" />
						</>
					),
				},
			],
		},
	);
	return { requests, router };
};

const openGuide = async (
	user: ReturnType<typeof userEvent.setup>,
	menu: string | RegExp = "User menu",
) => {
	await user.click(await screen.findByRole("button", { name: menu }));
	await user.click(
		await screen.findByRole("menuitem", { name: "Dashboard guide" }),
	);
	await waitFor(() =>
		expect(screen.getByLabelText("How do I...")).toHaveFocus(),
	);
};

const askQuestion = async (
	question: string,
	menu: string | RegExp = "User menu",
) => {
	const user = userEvent.setup();
	await openGuide(user, menu);
	await user.type(screen.getByLabelText("How do I..."), question);
	await user.click(screen.getByRole("button", { name: "Ask" }));
	return user;
};

describe("ForkDashboardGuide", () => {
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

	it.each([
		["/", "User menu"],
		["/agents", /Account menu/],
	])("from %s, shows the chat box on Agents", async (route, menu) => {
		const { router } = setup({ guideId: "start_chat", route });
		const user = await askQuestion("How do I start a chat?", menu);
		await user.click(await screen.findByRole("button", { name: "Show me" }));

		expect(router.state.location.pathname).toBe("/agents");
		await waitFor(() =>
			expect(screen.getByLabelText("Chat message")).toHaveFocus(),
		);
	});

	it("keeps the panel when it leaves Agents", async () => {
		const { router } = setup({ guideId: "create_workspace", route: "/agents" });
		const user = await askQuestion(
			"How do I create a workspace?",
			/Account menu/,
		);
		await user.click(await screen.findByRole("button", { name: "Show me" }));

		expect(router.state.location.pathname).toBe("/workspaces");
		await waitFor(() =>
			expect(
				screen.getByRole("button", { name: "New workspace" }),
			).toHaveFocus(),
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

	it.each([
		["/", "User menu"],
		["/agents", /Account menu/],
	])(
		"on %s, takes focus from the menu and returns it on Escape",
		async (route, menu) => {
			setup({ route });
			const user = userEvent.setup();
			await openGuide(user, menu);

			await user.keyboard("{Escape}");

			expect(screen.getByRole("button", { name: menu })).toHaveFocus();
		},
	);

	it("sends one question while one is pending", async () => {
		let release: () => void = () => {};
		const { requests } = setup({
			pending: new Promise<void>((resolve) => {
				release = resolve;
			}),
		});
		const user = userEvent.setup();
		await openGuide(user);
		await user.type(screen.getByLabelText("How do I..."), "How do I start?");
		const ask = screen.getByRole("button", { name: "Ask" });
		await user.click(ask);
		await user.click(ask);
		await user.keyboard("{Enter}");
		release();

		await screen.findByText("Synthetic answer.");
		expect(requests).toEqual([
			{
				organizationId: MockDefaultOrganization.id,
				body: { question: "How do I start?" },
			},
		]);
	});
});
