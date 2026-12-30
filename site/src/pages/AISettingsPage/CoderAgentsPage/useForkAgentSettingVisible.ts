// This file is fork code: the visibility check that the fork sections of the
// Coder Agents settings page share.

import { useContext } from "react";
import { useQuery } from "react-query";
import { organizationsPermissions } from "#/api/queries/organizations";
import type { Experiment } from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";

/**
 * Whether the experiment is on and the user can read the organization's chat
 * model configs. The API answers other members with a 404, so a section
 * requests its setting only while this is true.
 */
export const useForkAgentSettingVisible = (
	organizationId: string,
	experiment: Experiment,
): boolean => {
	// Upstream stories and tests mount OrganizationAgentSettings without a
	// DashboardProvider, so a missing dashboard counts as the experiment off
	// instead of throwing like useDashboard.
	const isExperimentEnabled =
		useContext(DashboardContext)?.experiments.includes(experiment) ?? false;
	const permissionsQuery = useQuery({
		...organizationsPermissions([organizationId]),
		enabled: isExperimentEnabled,
	});
	return (
		isExperimentEnabled &&
		(permissionsQuery.data?.[organizationId]?.viewChatModelConfigs ?? false)
	);
};
