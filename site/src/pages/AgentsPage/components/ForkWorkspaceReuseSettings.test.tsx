// This file is fork code: tests for the fork-workspace-reuse experiment's
// personal confirmation preference.

import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClientProvider } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as forkWorkspaceReuseApi from "#/api/forkWorkspaceReuse";
import { myWorkspaceReuseConfirmationKey } from "#/api/queries/forkWorkspaceReuse";
import type {
	Experiment,
	ForkMemberWorkspaceReuseConfirmation,
	Organization,
} from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockEntitlements,
	MockOrganization,
	MockOrganization2,
	MockUserOwner,
	mockApiError,
} from "#/testHelpers/entities";
import {
	MockForkWorkspaceReuseConfirmation,
	MockForkWorkspaceReuseMandatedConfirmation,
	MockForkWorkspaceReuseOptedOutConfirmation,
} from "#/testHelpers/forkWorkspaceReuse";
import {
	createTestQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import { ForkWorkspaceReuseSettings } from "./ForkWorkspaceReuseSettings";

const auth = vi.hoisted(() => ({
	user: { organization_ids: [] as string[] },
}));
vi.mock("#/hooks/useAuthenticated", () => ({
	useAuthenticated: () => ({ user: auth.user, permissions: {} }),
}));

type RenderOptions = {
	experiments?: Experiment[];
	organizations?: Organization[];
	memberOf?: string[];
	confirmation?: ForkMemberWorkspaceReuseConfirmation;
	firstLoadFails?: boolean;
};

const renderSettings = ({
	experiments = ["fork-workspace-reuse"],
	organizations = [MockOrganization],
	memberOf = [MockOrganization.id],
	confirmation = MockForkWorkspaceReuseConfirmation,
	firstLoadFails = false,
}: RenderOptions = {}) => {
	auth.user = { ...MockUserOwner, organization_ids: memberOf };
	// The fake server keeps the saved preference so a refetch returns it.
	let stored = confirmation;
	const getConfirmation = vi
		.spyOn(forkWorkspaceReuseApi, "getMyWorkspaceReuseConfirmation")
		.mockImplementation(async () => stored);
	if (firstLoadFails) {
		getConfirmation.mockRejectedValueOnce(
			mockApiError({
				message: "Failed to load your workspace reuse preference.",
			}),
		);
	}
	const updatePreference = vi
		.spyOn(forkWorkspaceReuseApi, "updateMyWorkspaceReusePreference")
		.mockImplementation(async (_, req) => {
			stored = {
				skip_requested: req.skip_confirmation,
				mandated: stored.mandated,
				require_confirmation: stored.mandated || !req.skip_confirmation,
			};
			return stored;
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
					organizations,
					showOrganizations: organizations.length > 1,
					canViewOrganizationSettings: false,
				}}
			>
				<ForkWorkspaceReuseSettings />
			</DashboardContext.Provider>
		</QueryClientProvider>,
	);
	return { getConfirmation, updatePreference, queryClient };
};

const preferenceSwitch = () =>
	screen.findByRole("switch", { name: "Ask before attaching workspaces" });

const mandatedSwitch = () =>
	screen.findByRole("switch", {
		name: "Ask before attaching workspaces",
		description: "Your organization requires confirmation.",
	});

afterEach(() => {
	vi.restoreAllMocks();
});

describe("ForkWorkspaceReuseSettings", () => {
	it("requests nothing while the experiment is off", async () => {
		const { getConfirmation } = renderSettings({ experiments: [] });

		await new Promise((resolve) => setTimeout(resolve, 0));
		expect(getConfirmation).not.toHaveBeenCalled();
	});

	it("shows a load error and loads the preference again on retry", async () => {
		const { getConfirmation, updatePreference } = renderSettings({
			firstLoadFails: true,
		});
		const user = userEvent.setup();

		await screen.findByText("Failed to load your workspace reuse preference.");
		expect(
			screen.queryByRole("switch", { name: "Ask before attaching workspaces" }),
		).not.toBeInTheDocument();
		await user.click(
			screen.getByRole("button", {
				name: "Retry loading your workspace reuse preference",
			}),
		);

		expect(await preferenceSwitch()).toBeChecked();
		expect(getConfirmation).toHaveBeenCalledTimes(2);
		expect(updatePreference).not.toHaveBeenCalled();
	});

	it("asks by default and lets the member opt out", async () => {
		const { getConfirmation, updatePreference, queryClient } = renderSettings();
		const user = userEvent.setup();
		const toggle = await preferenceSwitch();
		// A refetch that never settles leaves the saved preference as the only
		// source of the new cache value.
		getConfirmation.mockImplementation(() => new Promise(() => {}));

		await user.click(toggle);

		expect(updatePreference.mock.lastCall).toStrictEqual([
			MockOrganization.id,
			{ skip_confirmation: true },
		]);
		await waitFor(() => expect(getConfirmation).toHaveBeenCalledTimes(2));
		expect(
			queryClient.getQueryData(
				myWorkspaceReuseConfirmationKey(MockOrganization.id),
			),
		).toStrictEqual(MockForkWorkspaceReuseOptedOutConfirmation);
	});

	it("lets a member who opted out ask again", async () => {
		const { updatePreference, queryClient } = renderSettings({
			confirmation: MockForkWorkspaceReuseOptedOutConfirmation,
		});
		const user = userEvent.setup();

		await user.click(await preferenceSwitch());

		expect(updatePreference.mock.lastCall).toStrictEqual([
			MockOrganization.id,
			{ skip_confirmation: false },
		]);
		await waitFor(() =>
			expect(
				queryClient.getQueryData(
					myWorkspaceReuseConfirmationKey(MockOrganization.id),
				),
			).toStrictEqual(MockForkWorkspaceReuseConfirmation),
		);
	});

	it("does not let a member weaken a mandate", async () => {
		const { updatePreference } = renderSettings({
			confirmation: MockForkWorkspaceReuseMandatedConfirmation,
		});
		const user = userEvent.setup();

		await user.click(await mandatedSwitch());

		expect(updatePreference).not.toHaveBeenCalled();
	});

	it("locks the switch when the organization changes its policy", async () => {
		const { getConfirmation, updatePreference, queryClient } = renderSettings();
		await preferenceSwitch();
		getConfirmation.mockResolvedValue(
			MockForkWorkspaceReuseMandatedConfirmation,
		);
		await queryClient.invalidateQueries();
		const user = userEvent.setup();

		await user.click(await mandatedSwitch());

		expect(updatePreference).not.toHaveBeenCalled();
	});

	it("saves the preference of each member organization separately", async () => {
		const { getConfirmation, updatePreference } = renderSettings({
			organizations: [MockOrganization, MockOrganization2],
			memberOf: [MockOrganization.id, MockOrganization2.id],
		});
		const user = userEvent.setup();

		await user.click(
			await screen.findByRole("switch", {
				name: `Ask before attaching workspaces in ${MockOrganization2.display_name}`,
			}),
		);

		expect(new Set(getConfirmation.mock.calls.map(([id]) => id))).toStrictEqual(
			new Set([MockOrganization.id, MockOrganization2.id]),
		);
		expect(updatePreference.mock.calls).toStrictEqual([
			[MockOrganization2.id, { skip_confirmation: true }],
		]);
	});

	it("skips organizations the user does not belong to", async () => {
		const { getConfirmation } = renderSettings({
			organizations: [MockOrganization, MockOrganization2],
			memberOf: [MockOrganization.id],
		});

		await preferenceSwitch();
		expect(getConfirmation.mock.calls.map(([id]) => id)).toStrictEqual([
			MockOrganization.id,
		]);
	});
});
