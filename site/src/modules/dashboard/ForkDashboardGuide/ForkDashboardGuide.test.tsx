import { screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { Outlet } from "react-router";
import { describe, expect, it } from "vitest";
import { MockDefaultOrganization } from "#/testHelpers/entities";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import { ForkDashboardGuide } from "./ForkDashboardGuide";

const setup = ({
	experiments = ["fork-dashboard-guide"],
}: {
	experiments?: string[];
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
				return HttpResponse.json({ answer: "Synthetic answer." });
			},
		),
	);
	renderWithAuth(
		<>
			<ForkDashboardGuide />
			<Outlet />
		</>,
		{ children: [{ index: true, element: <h1>Home</h1> }] },
	);
	return { requests };
};

describe("ForkDashboardGuide", () => {
	it("asks the default organization with the trimmed question", async () => {
		const { requests } = setup();
		const user = userEvent.setup();
		await user.click(
			await screen.findByRole("button", { name: "Dashboard guide" }),
		);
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
