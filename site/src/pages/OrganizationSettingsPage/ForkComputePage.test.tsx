import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { computeInventory } from "#/api/queries/forkCompute";
import { toast } from "#/components/Toaster/toast";
import { MockOrganization } from "#/testHelpers/entities";
import { MockComputeGit } from "#/testHelpers/forkCompute";
import { renderWithOrganizationSettingsLayout } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import ForkComputePage from "./ForkComputePage";
import { ForkComputeView } from "./ForkComputeView";

const path = `/api/v2/organizations/${MockOrganization.id}/compute`;
const mockInventory = { can_manage: true, instances: [MockComputeGit] };
const { queryKey } = computeInventory(MockOrganization.id);

const renderInventory = () => {
	const requests: string[] = [];
	server.use(
		http.get("/api/v2/experiments", () => HttpResponse.json(["fork-compute"])),
		http.get("/api/v2/notifications/inbox", () =>
			HttpResponse.json({ notifications: [], unread_count: 0 }),
		),
		http.post("/api/v2/authcheck", () =>
			HttpResponse.json({ [`${MockOrganization.id}.viewMembers`]: true }),
		),
		http.get(path, () => {
			requests.push("inventory");
			return HttpResponse.json(mockInventory);
		}),
		http.post(`${path}/probes/:id`, ({ params }) => {
			requests.push(`probe ${params.id}`);
			return HttpResponse.text("catalog changed; retry", { status: 409 });
		}),
		http.delete(`${path}/bindings/:id`, ({ params }) => {
			requests.push(`revoke ${params.id}`);
			return new HttpResponse(null, { status: 204 });
		}),
	);
	const { queryClient } = renderWithOrganizationSettingsLayout(
		<ForkComputePage />,
		{
			route: `/organizations/${MockOrganization.name}/compute`,
			path: "/organizations/:organization/compute",
		},
	);
	return { requests, queryClient };
};

it.each([403, 404])(
	"discards cached instances after a %i even when the next refresh fails",
	async (status) => {
		const { queryClient } = renderInventory();
		await screen.findByRole("button", { name: "Probe engineering" });
		server.use(
			http.get(path, () => new HttpResponse(null, { status }), { once: true }),
			http.get(path, () => new HttpResponse(null, { status: 503 }), {
				once: true,
			}),
		);
		await act(() => queryClient.refetchQueries({ queryKey }));
		await act(() => queryClient.refetchQueries({ queryKey }));
		expect(queryClient.getQueryData(queryKey)).not.toHaveProperty("instances");
		await act(() => queryClient.refetchQueries({ queryKey }));
		expect(queryClient.getQueryData(queryKey)).toEqual(mockInventory);
	},
);

it("refreshes health and advises a retry after a probe conflict", async () => {
	const user = userEvent.setup();
	const toastError = vi.spyOn(toast, "error");
	const { requests } = renderInventory();
	await user.click(
		await screen.findByRole("button", { name: "Probe engineering" }),
	);
	await waitFor(() =>
		expect(requests).toEqual([
			"inventory",
			`probe ${MockComputeGit.id}`,
			"inventory",
		]),
	);
	await waitFor(() =>
		expect(toastError).toHaveBeenCalledWith(
			expect.stringMatching(/catalog changed.*retry/i),
		),
	);
});

it("keeps a pending probe keyboard reachable without allowing another request", async () => {
	const user = userEvent.setup();
	const onProbe = vi.fn();
	render(
		<ForkComputeView
			inventory={mockInventory}
			error={null}
			pending
			onProbe={onProbe}
			onRevoke={vi.fn()}
		/>,
	);
	await user.tab();
	expect(
		screen.getByRole("button", { name: "Probe engineering" }),
	).toHaveFocus();
	await user.keyboard("{Enter}");
	expect(onProbe).not.toHaveBeenCalled();
});

it("revokes the binding only after confirmation and refreshes the inventory", async () => {
	const user = userEvent.setup();
	const { requests } = renderInventory();
	await user.click(
		await screen.findByRole("button", {
			name: /Revoke clone for .* on engineering \(orders\)/,
		}),
	);
	const dialog = await screen.findByRole("dialog");
	expect(requests).toEqual(["inventory"]);
	await user.click(within(dialog).getByRole("button", { name: "Revoke" }));
	await waitFor(() =>
		expect(requests).toEqual([
			"inventory",
			`revoke ${MockComputeGit.bindings[0].id}`,
			"inventory",
		]),
	);
});

it("explains a stale inventory in the open dialog and returns focus to the instance on cancel", async () => {
	const user = userEvent.setup();
	const { queryClient } = renderInventory();
	await user.click(await screen.findByRole("button", { name: /Revoke clone/ }));
	await screen.findByRole("dialog");
	server.use(http.get(path, () => new HttpResponse(null, { status: 503 })));
	await act(() => queryClient.refetchQueries({ queryKey }));
	const dialog = await screen.findByRole("dialog", {
		description: /inventory is stale/i,
	});
	await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
	await waitFor(() =>
		expect(screen.getByRole("heading", { name: "engineering" })).toHaveFocus(),
	);
});
