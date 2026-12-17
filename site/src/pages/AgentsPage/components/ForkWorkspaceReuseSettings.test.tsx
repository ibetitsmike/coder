// This file is fork code: tests for the fork-workspace-reuse experiment's
// personal confirmation preference.

import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClientProvider } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as forkWorkspaceReuseApi from "#/api/forkWorkspaceReuse";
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
} from "#/testHelpers/entities";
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

const unmandated: ForkMemberWorkspaceReuseConfirmation = {
	skip_requested: false,
	mandated: false,
	require_confirmation: true,
};

type RenderOptions = {
	experiments?: Experiment[];
	organizations?: Organization[];
	memberOf?: string[];
	confirmation?: ForkMemberWorkspaceReuseConfirmation;
};

const renderSettings = ({
	experiments = ["fork-workspace-reuse"],
	organizations = [MockOrganization],
	memberOf = [MockOrganization.id],
	confirmation = unmandated,
}: RenderOptions = {}) => {
	auth.user = { ...MockUserOwner, organization_ids: memberOf };
	// The fake server keeps the saved preference so a refetch returns it.
	let stored = confirmation;
	const getConfirmation = vi
		.spyOn(forkWorkspaceReuseApi, "getMyWorkspaceReuseConfirmation")
		.mockImplementation(async () => stored);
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

afterEach(() => {
	vi.restoreAllMocks();
});

describe("ForkWorkspaceReuseSettings", () => {
	it("renders nothing and requests nothing while the experiment is off", () => {
		const { getConfirmation } = renderSettings({ experiments: [] });

		expect(
			screen.queryByText("Ask before a chat attaches an existing workspace"),
		).not.toBeInTheDocument();
		expect(getConfirmation).not.toHaveBeenCalled();
	});

	it("asks by default and lets the member opt out", async () => {
		const { updatePreference } = renderSettings();
		const user = userEvent.setup();

		const toggle = await preferenceSwitch();
		expect(toggle).toBeChecked();
		expect(toggle).toBeEnabled();
		await user.click(toggle);

		expect(updatePreference.mock.lastCall).toStrictEqual([
			MockOrganization.id,
			{ skip_confirmation: true },
		]);
		await waitFor(() => expect(toggle).not.toBeChecked());
	});

	it("lets a member who opted out ask again", async () => {
		const { updatePreference } = renderSettings({
			confirmation: {
				skip_requested: true,
				mandated: false,
				require_confirmation: false,
			},
		});
		const user = userEvent.setup();

		const toggle = await preferenceSwitch();
		expect(toggle).not.toBeChecked();
		await user.click(toggle);

		expect(updatePreference.mock.lastCall).toStrictEqual([
			MockOrganization.id,
			{ skip_confirmation: false },
		]);
	});

	it("does not let a member weaken a mandate", async () => {
		const { updatePreference } = renderSettings({
			confirmation: {
				skip_requested: true,
				mandated: true,
				require_confirmation: true,
			},
		});
		const user = userEvent.setup();

		const toggle = await preferenceSwitch();
		expect(toggle).toBeChecked();
		expect(toggle).toBeDisabled();
		expect(toggle).toHaveAccessibleDescription(
			"Your organization requires confirmation.",
		);
		await user.click(toggle);

		expect(updatePreference).not.toHaveBeenCalled();
	});

	it("locks the switch when the organization changes its policy", async () => {
		const { getConfirmation, queryClient } = renderSettings();

		const toggle = await preferenceSwitch();
		expect(toggle).toBeEnabled();
		getConfirmation.mockResolvedValue({
			skip_requested: false,
			mandated: true,
			require_confirmation: true,
		});
		await queryClient.invalidateQueries();

		await waitFor(() => expect(toggle).toBeDisabled());
		expect(toggle).toBeChecked();
	});

	it("shows one row per member organization", async () => {
		const { getConfirmation } = renderSettings({
			organizations: [MockOrganization, MockOrganization2],
			memberOf: [MockOrganization.id, MockOrganization2.id],
		});

		expect(
			await screen.findByRole("switch", {
				name: `Ask before attaching workspaces in ${MockOrganization.display_name}`,
			}),
		).toBeInTheDocument();
		expect(
			await screen.findByRole("switch", {
				name: `Ask before attaching workspaces in ${MockOrganization2.display_name}`,
			}),
		).toBeInTheDocument();
		expect(getConfirmation.mock.calls.map(([id]) => id).sort()).toStrictEqual(
			[MockOrganization.id, MockOrganization2.id].sort(),
		);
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
