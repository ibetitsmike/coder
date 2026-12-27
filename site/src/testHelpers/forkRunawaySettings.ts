// This file is fork code: fixtures for the fork-runaway-guard experiment's
// organization settings.

import type {
	ForkOrganizationRunawaySettingsResponse,
	ForkRunawaySettingValues,
} from "#/api/typesGenerated";

/** The settings of an organization that stored none. */
export const MockForkRunawayDefaults: ForkRunawaySettingValues = {
	mode: "observe",
	same_result_hint: 15,
	same_result_pause: 30,
	same_failure_hint: 10,
	same_failure_pause: 20,
	same_failure_slow_hint: 30,
	same_failure_slow_pause: 60,
	no_new_command_hint: 50,
	no_new_command_pause: 100,
	max_chats_per_root_chat: 100,
	max_chats_per_user: 200,
	max_workspaces_per_root_chat: 10,
	max_workspaces_per_user: 20,
};

/** An organization that changed both values of a rule and a creation limit. */
export const MockForkOrganizationRunawaySettings: ForkOrganizationRunawaySettingsResponse =
	{
		organization: {
			same_result_hint: 20,
			same_result_pause: 40,
			max_workspaces_per_user: 50,
		},
		default: MockForkRunawayDefaults,
		effective: {
			...MockForkRunawayDefaults,
			same_result_hint: 20,
			same_result_pause: 40,
			max_workspaces_per_user: 50,
		},
	};
