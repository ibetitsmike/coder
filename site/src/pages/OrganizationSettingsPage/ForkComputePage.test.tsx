import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { computeInventoryKey } from "#/api/queries/forkCompute";
import { toast } from "#/components/Toaster/toast";
import { createDeferred } from "#/testHelpers/deferred";
import { MockOrganization } from "#/testHelpers/entities";
import { MockComputeGit } from "#/testHelpers/forkCompute";
import { renderWithOrganizationSettingsLayout } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import ForkComputePage from "./ForkComputePage";
import { ForkComputeView } from "./ForkComputeView";

const path = `/api/v2/organizations/${MockOrganization.id}/compute`;
const mockInventory = {
	can_manage: true,
	workspace_count: 0,
	instances: [MockComputeGit],
};
const queryKey = computeInventoryKey(MockOrganization.id);

const renderInventory = (inventory = mockInventory) => {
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
			return HttpResponse.json(inventory);
		}),
		http.post(`${path}/probes/:id`, ({ params }) => {
			requests.push(`probe ${params.id}`);
			return HttpResponse.text("catalog changed; retry", { status: 409 });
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

it("requests the next page of workspaces without repeating the first page", async () => {
	const user = userEvent.setup();
	const { queryClient } = renderInventory({
		...mockInventory,
		workspace_count: 101,
	});
	const next = await screen.findByRole("button", { name: "Next page" });
	const offsets: string[] = [];
	server.use(
		http.get(path, ({ request }) => {
			const params = new URL(request.url).searchParams;
			offsets.push(`${params.get("offset")}:${params.get("limit")}`);
			return HttpResponse.json({
				...mockInventory,
				workspace_count: 101,
				instances: [],
			});
		}),
	);
	await user.click(next);
	expect(
		screen.getByRole("region", { name: "Compute inventory" }),
	).toHaveFocus();
	await user.click(
		await screen.findByRole("button", { name: "Previous page" }),
	);
	await waitFor(() => expect(offsets).toEqual(["50:50", "0:50"]));

	for (const { name, count } of [
		{ name: "Page 3", count: 100 },
		{ name: "Next page", count: 50 },
	]) {
		(await screen.findByRole("button", { name })).focus();
		server.use(
			http.get(path, () =>
				HttpResponse.json({ ...mockInventory, workspace_count: count }),
			),
		);
		await act(() => queryClient.refetchQueries({ queryKey }));
		await waitFor(() =>
			expect(
				screen.getByRole("region", { name: "Compute inventory" }),
			).toHaveFocus(),
		);
	}
});

it.each([403, 404])(
	"discards cached instances after a %i even when the next refresh fails",
	async (status) => {
		const { queryClient } = renderInventory();
		const user = userEvent.setup();
		await user.click(
			await screen.findByRole("button", { name: /Revoke clone/ }),
		);
		await screen.findByRole("dialog");
		server.use(
			http.get(path, () => new HttpResponse(null, { status }), { once: true }),
			http.get(path, () => new HttpResponse(null, { status: 503 }), {
				once: true,
			}),
		);
		await act(() => queryClient.refetchQueries({ queryKey }));
		await waitFor(() =>
			expect(
				screen.getByRole("region", { name: "Compute inventory" }),
			).toHaveFocus(),
		);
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

it("preserves focus on a pending probe until the action disappears", async () => {
	const user = userEvent.setup();
	const onProbe = vi.fn();
	const props = {
		inventory: mockInventory,
		page: 1,
		onPageChange: vi.fn(),
		error: null,
		onProbe,
		onRevoke: vi.fn(),
	};
	const { rerender } = render(<ForkComputeView {...props} pending={false} />);
	await user.tab();
	rerender(<ForkComputeView {...props} pending />);
	expect(
		screen.getByRole("button", { name: "Probe engineering" }),
	).toHaveFocus();
	await user.keyboard("{Enter}");
	expect(onProbe).not.toHaveBeenCalled();
	const denied = (
		<ForkComputeView
			{...props}
			inventory={undefined}
			error={new Error("Access denied")}
			pending={false}
		/>
	);
	rerender(denied);
	expect(
		screen.getByRole("region", { name: "Compute inventory" }),
	).toHaveFocus();

	rerender(<ForkComputeView {...props} pending />);
	await user.tab();
	await user.click(document.body);
	rerender(denied);
	expect(document.body).toHaveFocus();
});

it("revokes the binding only after confirmation and supersedes an in-flight page load", async () => {
	const user = userEvent.setup();
	const { requests, queryClient } = renderInventory({
		...mockInventory,
		workspace_count: 51,
	});
	const revoke = createDeferred<undefined>();
	server.use(
		http.delete(`${path}/bindings/:id`, async ({ params }) => {
			requests.push(`revoke ${params.id}`);
			await revoke.promise;
			return new HttpResponse(null, { status: 204 });
		}),
	);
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
		]),
	);

	await user.click(screen.getByRole("button", { name: "Next page" }));
	const previous = await screen.findByRole("button", { name: "Previous page" });
	const stale = createDeferred<undefined>();
	const mockRefreshedInventory = {
		...mockInventory,
		instances: [{ ...MockComputeGit, bindings: [] }],
	};
	server.use(
		http.get(
			path,
			async () => {
				requests.push("snapshot");
				await stale.promise;
				return HttpResponse.json(mockInventory);
			},
			{ once: true },
		),
		http.get(path, () => HttpResponse.json(mockRefreshedInventory)),
	);
	await user.click(previous);
	await waitFor(() => expect(requests).toContain("snapshot"));
	revoke.resolve(undefined);
	try {
		await waitFor(() =>
			expect(queryClient.getQueryData(queryKey)).toEqual(
				mockRefreshedInventory,
			),
		);
	} finally {
		stale.resolve(undefined);
	}
});

it("explains a stale inventory in the open dialog and returns focus to the instance on cancel", async () => {
	const user = userEvent.setup();
	const { queryClient } = renderInventory();
	await user.click(await screen.findByRole("button", { name: /Revoke clone/ }));
	const initialDialog = await screen.findByRole("dialog");
	within(initialDialog).getByRole("button", { name: "Revoke" }).focus();
	server.use(http.get(path, () => new HttpResponse(null, { status: 503 })));
	await act(() => queryClient.refetchQueries({ queryKey }));
	const dialog = await screen.findByRole("dialog", {
		description: /inventory is stale/i,
	});
	expect(within(dialog).getByText(/This prevents renewal/)).toHaveFocus();
	await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
	await waitFor(() =>
		expect(screen.getByRole("heading", { name: "engineering" })).toHaveFocus(),
	);
	await user.tab();
	await user.tab();
	const revoke = screen.getByRole("button", {
		name: /Revoke clone/,
		description: /refresh/i,
	});
	expect(revoke).toHaveFocus();
	await user.keyboard("{Enter}");
	expect(revoke).toHaveFocus();
});
