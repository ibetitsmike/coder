// This file is fork code: tests for the fork-workspace-reuse experiment's
// organization policy section.

import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClientProvider, QueryObserver } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as forkWorkspaceReuseApi from "#/api/forkWorkspaceReuse";
import {
	myWorkspaceReuseConfirmation,
	organizationWorkspaceReusePolicyKey,
} from "#/api/queries/forkWorkspaceReuse";
import type {
	Experiment,
	ForkOrganizationWorkspaceReusePolicy,
} from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
	mockApiError,
} from "#/testHelpers/entities";
import {
	MockForkWorkspaceReuseMandatedPolicy,
	MockForkWorkspaceReuseOptedOutConfirmation,
	MockForkWorkspaceReusePolicy,
} from "#/testHelpers/forkWorkspaceReuse";
import {
	createTestQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import { ForkWorkspaceReusePolicy } from "./ForkWorkspaceReusePolicy";

const orgId = MockDefaultOrganization.id;

type RenderOptions = {
	experiments?: Experiment[];
	canEdit?: boolean;
	policy?: ForkOrganizationWorkspaceReusePolicy;
	firstLoadFails?: boolean;
};

const renderPolicy = ({
	experiments = ["fork-workspace-reuse"],
	canEdit = true,
	policy = MockForkWorkspaceReusePolicy,
	firstLoadFails = false,
}: RenderOptions = {}) => {
	// The fake server keeps the saved policy so a refetch returns it.
	let stored = policy;
	const getPolicy = vi
		.spyOn(forkWorkspaceReuseApi, "getOrganizationWorkspaceReusePolicy")
		.mockImplementation(async () => stored);
	if (firstLoadFails) {
		getPolicy.mockRejectedValueOnce(
			mockApiError({ message: "Failed to load the workspace reuse policy." }),
		);
	}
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
	it("requests nothing while the experiment is off", async () => {
		const { getPolicy } = renderPolicy({ experiments: [] });

		await new Promise((resolve) => setTimeout(resolve, 0));
		expect(getPolicy).not.toHaveBeenCalled();
	});

	it("shows a load error and loads the policy again on retry", async () => {
		const { getPolicy, updatePolicy } = renderPolicy({ firstLoadFails: true });
		const user = userEvent.setup();

		await screen.findByText("Failed to load the workspace reuse policy.");
		await user.click(
			screen.getByRole("button", {
				name: "Retry loading the workspace reuse policy",
			}),
		);

		await waitFor(() => expect(getPolicy).toHaveBeenCalledTimes(2));
		await waitFor(() =>
			expect(
				screen.queryByText("Failed to load the workspace reuse policy."),
			).not.toBeInTheDocument(),
		);
		expect(await policySwitch()).not.toBeChecked();
		expect(updatePolicy).not.toHaveBeenCalled();
	});

	it("lets an editor mandate confirmation", async () => {
		const { getPolicy, updatePolicy, queryClient } = renderPolicy();
		const user = userEvent.setup();
		const toggle = await policySwitch();
		// A refetch that never settles leaves the saved policy as the only
		// source of the new cache value.
		getPolicy.mockImplementation(() => new Promise(() => {}));

		await user.click(toggle);

		expect(updatePolicy.mock.lastCall).toStrictEqual([
			orgId,
			MockForkWorkspaceReuseMandatedPolicy,
		]);
		await waitFor(() => expect(getPolicy).toHaveBeenCalledTimes(2));
		expect(
			queryClient.getQueryData(organizationWorkspaceReusePolicyKey(orgId)),
		).toStrictEqual(MockForkWorkspaceReuseMandatedPolicy);
	});

	it("lets an editor lift the mandate", async () => {
		const { updatePolicy, queryClient } = renderPolicy({
			policy: MockForkWorkspaceReuseMandatedPolicy,
		});
		const user = userEvent.setup();

		await user.click(await policySwitch());

		expect(updatePolicy.mock.lastCall).toStrictEqual([
			orgId,
			MockForkWorkspaceReusePolicy,
		]);
		await waitFor(() =>
			expect(
				queryClient.getQueryData(organizationWorkspaceReusePolicyKey(orgId)),
			).toStrictEqual(MockForkWorkspaceReusePolicy),
		);
	});

	it("sends no change for a member who cannot edit the policy", async () => {
		const { updatePolicy } = renderPolicy({
			canEdit: false,
			policy: MockForkWorkspaceReuseMandatedPolicy,
		});
		const user = userEvent.setup();

		await user.click(await policySwitch());

		expect(updatePolicy).not.toHaveBeenCalled();
	});

	it("reloads the member's policy in force after a change", async () => {
		const { queryClient } = renderPolicy();
		const getConfirmation = vi
			.spyOn(forkWorkspaceReuseApi, "getMyWorkspaceReuseConfirmation")
			.mockResolvedValue(MockForkWorkspaceReuseOptedOutConfirmation);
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
