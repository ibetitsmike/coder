import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { MockOrganization } from "#/testHelpers/entities";
import { MockComputeDatabase } from "#/testHelpers/forkCompute";
import { renderWithOrganizationSettingsLayout } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import ForkComputePage from "./ForkComputePage";

const renderInventory = () => {
	const path = `/api/v2/organizations/${MockOrganization.id}/compute`;
	const requests: string[] = [];
	server.use(
		http.get("/api/v2/experiments", () => HttpResponse.json(["fork-compute"])),
		http.post("/api/v2/authcheck", () =>
			HttpResponse.json({ [`${MockOrganization.id}.viewMembers`]: true }),
		),
		http.get(path, () => {
			requests.push("inventory");
			return HttpResponse.json({
				can_manage: true,
				instances: [MockComputeDatabase],
			});
		}),
		http.post(`${path}/probes/:id`, ({ params }) => {
			requests.push(`probe ${params.id}`);
			return HttpResponse.json({ message: "Probe failed." }, { status: 502 });
		}),
		http.delete(`${path}/bindings/:id`, ({ params }) => {
			requests.push(`revoke ${params.id}`);
			return new HttpResponse(null, { status: 204 });
		}),
	);
	renderWithOrganizationSettingsLayout(<ForkComputePage />, {
		route: `/organizations/${MockOrganization.name}/compute`,
		path: "/organizations/:organization/compute",
	});
	return requests;
};

it("refreshes health after a failed probe of the selected instance", async () => {
	const user = userEvent.setup();
	const requests = renderInventory();
	await user.click(await screen.findByRole("button", { name: "Probe orders" }));
	await waitFor(() =>
		expect(requests).toEqual([
			"inventory",
			`probe ${MockComputeDatabase.id}`,
			"inventory",
		]),
	);
});

it("revokes the binding only after confirmation and refreshes the inventory", async () => {
	const user = userEvent.setup();
	const requests = renderInventory();
	await user.click(
		await screen.findByRole("button", {
			name: /Revoke database.read for workload\/reports/,
		}),
	);
	const dialog = await screen.findByRole("dialog");
	expect(requests).toEqual(["inventory"]);
	await user.click(within(dialog).getByRole("button", { name: "Revoke" }));
	await waitFor(() =>
		expect(requests).toEqual([
			"inventory",
			`revoke ${MockComputeDatabase.bindings[0].id}`,
			"inventory",
		]),
	);
});
