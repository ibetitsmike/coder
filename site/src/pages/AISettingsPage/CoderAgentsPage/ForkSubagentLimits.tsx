// This file is fork code: the fork-nested-subagents experiment's subagent
// limits section, rendered after the upstream organization agent settings.

import { useMutation, useQuery, useQueryClient } from "react-query";
import {
	organizationSubagentLimits,
	updateOrganizationSubagentLimits,
} from "#/api/queries/forkSubagentLimits";
import type { Organization } from "#/api/typesGenerated";
import { ForkSubagentLimitsSettings } from "./components/ForkSubagentLimitsSettings";
import { useForkAgentSettingVisible } from "./useForkAgentSettingVisible";

type ForkSubagentLimitsProps = {
	organization: Organization;
	canEdit: boolean;
};

/**
 * Renders the organization's subagent limits when fork-nested-subagents is on
 * and the user can read the organization's chat model configs.
 */
export const ForkSubagentLimits: React.FC<ForkSubagentLimitsProps> = ({
	organization,
	canEdit,
}) => {
	const queryClient = useQueryClient();
	const isVisible = useForkAgentSettingVisible(
		organization.id,
		"fork-nested-subagents",
	);
	const limitsQuery = useQuery({
		...organizationSubagentLimits(organization.id),
		enabled: isVisible,
	});
	const saveMutation = useMutation(
		updateOrganizationSubagentLimits(queryClient, organization.id),
	);

	if (!isVisible) {
		return null;
	}
	return (
		<div className="rounded-lg border border-solid border-border px-6 py-7">
			<ForkSubagentLimitsSettings
				limits={limitsQuery.data}
				isLoading={limitsQuery.isLoading}
				loadError={limitsQuery.error}
				canEdit={canEdit}
				onSave={saveMutation.mutate}
				isSaving={saveMutation.isPending}
				saveError={saveMutation.error}
			/>
		</div>
	);
};
