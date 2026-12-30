// This file is fork code: tests for the fork-runaway-guard experiment's
// organization settings section.

import { act, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { type QueryClient, QueryClientProvider } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import { API } from "#/api/api";
import * as forkRunawaySettingsApi from "#/api/forkRunawaySettings";
import { organizationRunawaySettings } from "#/api/queries/forkRunawaySettings";
import { organizationsPermissions } from "#/api/queries/organizations";
import type {
	Experiment,
	ForkOrganizationRunawaySettingsResponse,
} from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import { MockForkOrganizationRunawaySettings } from "#/testHelpers/forkRunawaySettings";
import {
	createTestQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import { ForkOrganizationAgentSettings } from "./ForkOrganizationAgentSettings";

const orgId = MockDefaultOrganization.id;

type RenderOptions = {
	experiments?: Experiment[];
	canView?: boolean;
	canEdit?: boolean;
	settings?: ForkOrganizationRunawaySettingsResponse;
};

const renderSettings = ({
	experiments = ["fork-runaway-guard"],
	canView = true,
	canEdit = true,
	settings = MockForkOrganizationRunawaySettings,
}: RenderOptions = {}) => {
	const getSettings = vi
		.spyOn(forkRunawaySettingsApi, "getOrganizationRunawaySettings")
		.mockResolvedValue(settings);
	const updateSettings = vi
		.spyOn(forkRunawaySettingsApi, "updateOrganizationRunawaySettings")
		.mockResolvedValue(MockForkOrganizationRunawaySettings);
	vi.spyOn(API, "checkAuthorization").mockResolvedValue({
		[`${orgId}.viewChatModelConfigs`]: canView,
	});
	const queryClient = createTestQueryClient();
	// The Coder Agents page fetches these permissions before it renders the
	// section, so they are already cached when it mounts.
	queryClient.setQueryData(organizationsPermissions([orgId]).queryKey, {
		[orgId]: { viewChatModelConfigs: canView },
	});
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
				<ForkOrganizationAgentSettings
					organization={MockDefaultOrganization}
					canEdit={canEdit}
				/>
			</DashboardContext.Provider>
		</QueryClientProvider>,
	);
	return { getSettings, updateSettings, queryClient };
};

const findRuleField = async (rule: string, label: "Hint" | "Pause") =>
	within(await screen.findByRole("group", { name: rule })).getByLabelText(
		label,
	);

const save = () =>
	userEvent.click(screen.getByRole("button", { name: "Save" }));

/** The settings after another administrator changed one of them. */
const refetched: ForkOrganizationRunawaySettingsResponse = {
	...MockForkOrganizationRunawaySettings,
	organization: { max_chats_per_user: 7 },
	effective: {
		...MockForkOrganizationRunawaySettings.default,
		max_chats_per_user: 7,
	},
};

/** Replaces the settings in the cache, as a refetch does. */
const refetch = (
	queryClient: QueryClient,
	settings: ForkOrganizationRunawaySettingsResponse,
) =>
	act(async () => {
		queryClient.setQueryData(
			organizationRunawaySettings(orgId).queryKey,
			settings,
		);
	});

afterEach(() => {
	vi.restoreAllMocks();
});

describe("ForkRunawaySettings", () => {
	it("saves the changes with the other set values", async () => {
		const { updateSettings, queryClient } = renderSettings();
		updateSettings.mockResolvedValueOnce(refetched);

		await userEvent.click(await screen.findByRole("radio", { name: "Off" }));
		await userEvent.type(
			await findRuleField("Same slow failure", "Pause"),
			"90",
		);
		await save();

		expect(updateSettings.mock.lastCall).toStrictEqual([
			orgId,
			{
				mode: "off",
				same_result_hint: 20,
				same_result_pause: 40,
				same_failure_slow_pause: 90,
				max_workspaces_per_user: 50,
			},
		]);
		await waitFor(() =>
			expect(
				queryClient.getQueryData(organizationRunawaySettings(orgId).queryKey),
			).toStrictEqual(refetched),
		);
	});

	it("keeps every stored value when only the mode changes", async () => {
		const numbers = {
			same_result_hint: 11,
			same_result_pause: 12,
			same_failure_hint: 13,
			same_failure_pause: 14,
			same_failure_slow_hint: 15,
			same_failure_slow_pause: 16,
			no_new_command_hint: 17,
			no_new_command_pause: 18,
			max_chats_per_root_chat: 19,
			max_chats_per_user: 20,
			max_workspaces_per_root_chat: 21,
			max_workspaces_per_user: 22,
		};
		const { updateSettings } = renderSettings({
			settings: {
				organization: { mode: "observe", ...numbers },
				default: MockForkOrganizationRunawaySettings.default,
				effective: { mode: "observe", ...numbers },
			},
		});

		await userEvent.click(await screen.findByRole("radio", { name: "Pause" }));
		await save();

		expect(updateSettings.mock.lastCall?.[1]).toStrictEqual({
			mode: "pause",
			...numbers,
		});
	});

	it("omits a cleared value and an unset mode from the request", async () => {
		const { updateSettings } = renderSettings();

		await userEvent.clear(await findRuleField("Same result", "Pause"));
		await save();

		expect(updateSettings.mock.lastCall).toStrictEqual([
			orgId,
			{ same_result_hint: 20, max_workspaces_per_user: 50 },
		]);
	});

	it.each([
		{ rule: "Same failure", label: "Hint", value: "1" },
		{ rule: "Same failure", label: "Hint", value: "200" },
		{ rule: "Same failure", label: "Pause", value: "2" },
		{ rule: "Same failure", label: "Pause", value: "201" },
		{ rule: "Same failure", label: "Pause", value: "abc" },
		{ rule: "Same result", label: "Hint", value: "40" },
		{ rule: "Same result", label: "Pause", value: "20" },
	] as const)(
		"does not save $rule $label at $value",
		async ({ rule, label, value }) => {
			const { updateSettings } = renderSettings();

			const input = await findRuleField(rule, label);
			await userEvent.clear(input);
			await userEvent.type(input, `${value}{Enter}`);

			expect(updateSettings).not.toHaveBeenCalled();
		},
	);

	it.each(["0", "10001"])(
		"does not save a creation limit of %s",
		async (value) => {
			const { updateSettings } = renderSettings();

			await userEvent.type(
				await screen.findByLabelText("Chats per user"),
				`${value}{Enter}`,
			);

			expect(updateSettings).not.toHaveBeenCalled();
		},
	);

	it("saves the lowest and highest values", async () => {
		const { updateSettings } = renderSettings();

		await userEvent.type(await findRuleField("Same failure", "Hint"), "2");
		await userEvent.type(await findRuleField("Same failure", "Pause"), "3");
		await userEvent.type(await findRuleField("No new command", "Hint"), "199");
		await userEvent.type(await findRuleField("No new command", "Pause"), "200");
		await userEvent.type(screen.getByLabelText("Chats per root chat"), "1");
		await userEvent.type(screen.getByLabelText("Chats per user"), "10000");
		await save();

		expect(updateSettings.mock.lastCall?.[1]).toMatchObject({
			same_failure_hint: 2,
			same_failure_pause: 3,
			no_new_command_hint: 199,
			no_new_command_pause: 200,
			max_chats_per_root_chat: 1,
			max_chats_per_user: 10000,
		});
	});

	it("saves the draft when the settings are refetched during an edit", async () => {
		const { updateSettings, queryClient } = renderSettings();

		await userEvent.type(
			await screen.findByLabelText("Workspaces per root chat"),
			"3",
		);
		await refetch(queryClient, refetched);
		await userEvent.type(
			screen.getByLabelText("Workspaces per root chat"),
			"5{Enter}",
		);

		expect(updateSettings.mock.lastCall?.[1]).toStrictEqual({
			same_result_hint: 20,
			same_result_pause: 40,
			max_workspaces_per_root_chat: 35,
			max_workspaces_per_user: 50,
		});
	});

	it("saves refetched settings when the form had no edit", async () => {
		const { updateSettings, queryClient } = renderSettings();

		await screen.findByLabelText("Workspaces per root chat");
		await refetch(queryClient, refetched);
		await userEvent.type(
			screen.getByLabelText("Workspaces per root chat"),
			"5{Enter}",
		);

		expect(updateSettings.mock.lastCall?.[1]).toStrictEqual({
			max_chats_per_user: 7,
			max_workspaces_per_root_chat: 5,
		});
	});

	it("saves settings that were refetched after a save", async () => {
		const { updateSettings, queryClient } = renderSettings();

		await userEvent.type(
			await screen.findByLabelText("Chats per root chat"),
			"9{Enter}",
		);
		await waitFor(() => expect(updateSettings).toHaveBeenCalledOnce());
		await refetch(queryClient, refetched);
		await userEvent.type(
			screen.getByLabelText("Workspaces per root chat"),
			"5{Enter}",
		);

		expect(updateSettings.mock.lastCall?.[1]).toStrictEqual({
			max_chats_per_user: 7,
			max_workspaces_per_root_chat: 5,
		});
	});

	// The save stores 050 as 50. The form must start from 50 then, or an edit
	// that is taken back leaves a draft that blocks the refetch.
	it("has no draft after a save and an edit that is taken back", async () => {
		const { updateSettings, queryClient } = renderSettings();

		const input = await screen.findByLabelText("Workspaces per user");
		await userEvent.clear(input);
		await userEvent.type(input, "050{Enter}");
		await waitFor(() => expect(updateSettings).toHaveBeenCalledOnce());
		await userEvent.type(screen.getByLabelText("Chats per user"), "5");
		await userEvent.clear(screen.getByLabelText("Chats per user"));
		await refetch(queryClient, refetched);
		await userEvent.type(
			screen.getByLabelText("Workspaces per root chat"),
			"5{Enter}",
		);

		expect(updateSettings.mock.lastCall?.[1]).toStrictEqual({
			max_chats_per_user: 7,
			max_workspaces_per_root_chat: 5,
		});
	});

	it("does not save an edit of a viewer", async () => {
		const { updateSettings } = renderSettings({ canEdit: false });

		await userEvent.click(await screen.findByRole("radio", { name: "Off" }));
		const input = screen.getByLabelText("Chats per user");
		await userEvent.type(input, "5{Enter}");

		expect(updateSettings).not.toHaveBeenCalled();
		expect(input).toBeDisabled();
	});

	it("does not request the settings while fork-runaway-guard is off", () => {
		const { getSettings } = renderSettings({ experiments: [] });

		expect(getSettings).not.toHaveBeenCalled();
	});

	it("does not request the settings for a member who cannot read them", () => {
		const { getSettings } = renderSettings({ canView: false });

		expect(getSettings).not.toHaveBeenCalled();
	});
});
