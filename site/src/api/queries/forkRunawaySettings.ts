// This file is fork code: query definitions for the fork-runaway-guard
// experiment's organization settings.

import { mutationOptions, type QueryClient, queryOptions } from "react-query";
import {
	getOrganizationRunawaySettings,
	updateOrganizationRunawaySettings as putOrganizationRunawaySettings,
} from "#/api/forkRunawaySettings";
import type { ForkOrganizationRunawaySettings } from "#/api/typesGenerated";

const organizationRunawaySettingsKey = (organizationId: string) =>
	["chats", "fork-runaway-settings", organizationId] as const;

/** Query options for an organization's runaway settings. */
export const organizationRunawaySettings = (organizationId: string) =>
	queryOptions({
		queryKey: organizationRunawaySettingsKey(organizationId),
		queryFn: ({ signal }) =>
			getOrganizationRunawaySettings(organizationId, signal),
	});

/** Mutation options that replace an organization's runaway settings. */
export const updateOrganizationRunawaySettings = (
	queryClient: QueryClient,
	organizationId: string,
) =>
	mutationOptions({
		mutationFn: (req: ForkOrganizationRunawaySettings) =>
			putOrganizationRunawaySettings(organizationId, req),
		onSuccess: (settings) => {
			queryClient.setQueryData(
				organizationRunawaySettingsKey(organizationId),
				settings,
			);
		},
	});
