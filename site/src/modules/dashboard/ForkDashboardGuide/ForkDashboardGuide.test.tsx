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
import { MockDefaultOrganization } from "#/testHelpers/entities";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import {
	ForkDashboardGuide,
	ForkDashboardGuideMenuItem,
} from "./ForkDashboardGuide";

const setup = () => {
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
			<ForkDashboardGuide />
			<Outlet />
		</>,
		{ children: [{ index: true, element: <h1>Home</h1> }] },
	);
	return { requests };
};

const openGuide = async (user: ReturnType<typeof userEvent.setup>) => {
	await user.click(await screen.findByRole("button", { name: "User menu" }));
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

	it("takes focus from the menu and returns it on Escape", async () => {
		setup();
		const user = userEvent.setup();
		await openGuide(user);

		await user.keyboard("{Escape}");

		expect(screen.getByRole("button", { name: "User menu" })).toHaveFocus();
	});

	it("sends one question while one is pending", async () => {
		const { requests } = setup();
		let release: () => void = () => {};
		const pending = new Promise<void>((resolve) => {
			release = resolve;
		});
		server.use(
			http.post(
				"/api/v2/chats/fork/organizations/:organizationId/dashboard-guide/ask",
				async ({ request }) => {
					requests.push({ organizationId: null, body: await request.json() });
					await pending;
					return HttpResponse.json({ answer: "Synthetic answer." });
				},
			),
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
			{ organizationId: null, body: { question: "How do I start?" } },
		]);
	});
});
