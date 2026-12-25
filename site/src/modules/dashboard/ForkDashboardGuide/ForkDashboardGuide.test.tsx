import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { Outlet } from "react-router";
import { describe, expect, it } from "vitest";
import {
	DropdownMenu,
	DropdownMenuContent,
	DropdownMenuTrigger,
} from "#/components/DropdownMenu/DropdownMenu";
import { UserSidebarFooter } from "#/pages/AgentsPage/components/ChatsSidebar/chats/UserSidebarFooter";
import { MockDefaultOrganization } from "#/testHelpers/entities";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import { ForkDashboardGuideMenuItem } from "./ForkDashboardGuide";

const setup = (pending?: Promise<void>, route = "/") => {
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
				return HttpResponse.json({ answer: "Synthetic answer." });
			},
		),
	);
	renderWithAuth(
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
			children: [{ index: true, element: <h1>Home</h1> }],
			// Agents has its own layout with an account menu, as in router.tsx.
			extraRoutes: [{ path: "/agents", element: <UserSidebarFooter /> }],
		},
	);
	return { requests };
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

describe("ForkDashboardGuide", () => {
	it("asks the default organization with the trimmed question", async () => {
		const { requests } = setup();
		const user = userEvent.setup();
		await openGuide(user);
		await user.type(
			screen.getByLabelText("How do I..."),
			"  How do I create a workspace?  ",
		);
		await user.click(screen.getByRole("button", { name: "Ask" }));

		await screen.findByText("Synthetic answer.");
		expect(requests).toEqual([
			{
				organizationId: MockDefaultOrganization.id,
				body: { question: "How do I create a workspace?" },
			},
		]);
	});

	it.each([
		["/", "User menu"],
		["/agents", /Account menu/],
	])(
		"on %s, takes focus from the menu and returns it on Escape",
		async (route, menu) => {
			setup(undefined, route);
			const user = userEvent.setup();
			await openGuide(user, menu);

			await user.keyboard("{Escape}");

			expect(screen.getByRole("button", { name: menu })).toHaveFocus();
		},
	);

	it("sends one question while one is pending", async () => {
		let release: () => void = () => {};
		const { requests } = setup(
			new Promise<void>((resolve) => {
				release = resolve;
			}),
		);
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
