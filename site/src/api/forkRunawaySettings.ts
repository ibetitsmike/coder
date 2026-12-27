// This file is fork code: the fork-runaway-guard experiment's organization
// settings calls live here so api.ts, an upstream file, stays unchanged.

import { API } from "./api";
import type {
	ForkOrganizationRunawaySettings,
	ForkOrganizationRunawaySettingsResponse,
} from "./typesGenerated";

const runawaySettingsPath = (organizationId: string) =>
	`/api/v2/chats/fork/organizations/${organizationId}/runaway-guard`;

/** Fetches the organization's runaway settings with the defaults. */
export const getOrganizationRunawaySettings = async (
	organizationId: string,
	signal?: AbortSignal,
): Promise<ForkOrganizationRunawaySettingsResponse> => {
	const response =
		await API.getAxiosInstance().get<ForkOrganizationRunawaySettingsResponse>(
			runawaySettingsPath(organizationId),
			{ signal },
		);
	return response.data;
};

/**
 * Replaces the organization's runaway settings. An omitted setting is unset
 * and uses its default.
 */
export const updateOrganizationRunawaySettings = async (
	organizationId: string,
	req: ForkOrganizationRunawaySettings,
): Promise<ForkOrganizationRunawaySettingsResponse> => {
	const response =
		await API.getAxiosInstance().put<ForkOrganizationRunawaySettingsResponse>(
			runawaySettingsPath(organizationId),
			req,
		);
	return response.data;
};
