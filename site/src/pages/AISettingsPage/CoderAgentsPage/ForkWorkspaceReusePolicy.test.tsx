// This file is fork code: tests for the fork-workspace-reuse experiment's
// organization policy section.

import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClientProvider, QueryObserver } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as forkWorkspaceReuseApi from "#/api/forkWorkspaceReuse";
import { myWorkspaceReuseConfirmation } from "#/api/queries/forkWorkspaceReuse";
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
import { ForkWorkspaceReusePolicy } from "./ForkWorkspaceReusePolicy";

const orgId = MockDefaultOrganization.id;

type RenderOptions = {
	experiments?: Experiment[];
	canEdit?: boolean;
	requireConfirmation?: boolean;
};

const renderPolicy = ({
	experiments = ["fork-workspace-reuse"],
	canEdit = true,
	requireConfirmation = false,
}: RenderOptions = {}) => {
	// The fake server keeps the saved policy so a refetch returns it.
	let stored = { require_confirmation: requireConfirmation };
	const getPolicy = vi
		.spyOn(forkWorkspaceReuseApi, "getOrganizationWorkspaceReusePolicy")
		.mockImplementation(async () => stored);
	const updatePolicy = vi
		.spyOn(forkWorkspaceReuseApi, "updateOrganizationWorkspaceReusePolicy")
		.mockImplementation(async (_, req) => {
			stored = req;
			return req;
		});
	const queryClient = createTestQueryClient();
	renderComponent(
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
				<ForkWorkspaceReusePolicy
					organization={MockDefaultOrganization}
					canEdit={canEdit}
				/>
			</DashboardContext.Provider>
		</QueryClientProvider>,
	);
	return { getPolicy, updatePolicy, queryClient };
};

const policySwitch = () =>
	screen.findByRole("switch", {
		name: "Require confirmation to reuse workspaces",
	});

afterEach(() => {
	vi.restoreAllMocks();
});

describe("ForkWorkspaceReusePolicy", () => {
	it("renders nothing and requests nothing while the experiment is off", () => {
		const { getPolicy } = renderPolicy({ experiments: [] });

		expect(screen.queryByRole("switch")).not.toBeInTheDocument();
		expect(getPolicy).not.toHaveBeenCalled();
	});

	it("lets an editor mandate confirmation", async () => {
		const { updatePolicy } = renderPolicy();
		const user = userEvent.setup();

		const toggle = await policySwitch();
		expect(toggle).not.toBeChecked();
		await user.click(toggle);

		expect(updatePolicy.mock.lastCall).toStrictEqual([
			orgId,
			{ require_confirmation: true },
		]);
		await waitFor(() => expect(toggle).toBeChecked());
	});

	it("lets an editor lift the mandate", async () => {
		const { updatePolicy } = renderPolicy({ requireConfirmation: true });
		const user = userEvent.setup();

		const toggle = await policySwitch();
		expect(toggle).toBeChecked();
		await user.click(toggle);

		expect(updatePolicy.mock.lastCall).toStrictEqual([
			orgId,
			{ require_confirmation: false },
		]);
	});

	it("keeps the policy read-only for a member who cannot edit it", async () => {
		const { updatePolicy } = renderPolicy({
			canEdit: false,
			requireConfirmation: true,
		});
		const user = userEvent.setup();

		const toggle = await policySwitch();
		expect(toggle).toBeChecked();
		expect(toggle).toBeDisabled();
		expect(
			screen.getByText(/You don't have permission to change this setting\./),
		).toBeInTheDocument();
		await user.click(toggle);

		expect(updatePolicy).not.toHaveBeenCalled();
	});

	it("reloads the member's policy in force after a change", async () => {
		const { queryClient } = renderPolicy();
		const getConfirmation = vi
			.spyOn(forkWorkspaceReuseApi, "getMyWorkspaceReuseConfirmation")
			.mockResolvedValue({
				skip_requested: true,
				mandated: false,
				require_confirmation: false,
			});
		// Stands in for the member preference section, which watches the
		// member's policy in force on another page.
		const observer = new QueryObserver(
			queryClient,
			myWorkspaceReuseConfirmation(orgId),
		);
		const unsubscribe = observer.subscribe(() => {});
		await waitFor(() => expect(getConfirmation).toHaveBeenCalledTimes(1));
		const user = userEvent.setup();

		await user.click(await policySwitch());

		await waitFor(() => expect(getConfirmation).toHaveBeenCalledTimes(2));
		unsubscribe();
	});
});
