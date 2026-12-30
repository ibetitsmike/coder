// This file is fork code: the fork-token-budget experiment's token budget
// section, rendered after the upstream organization agent settings.

import { useMutation, useQuery, useQueryClient } from "react-query";
import {
	organizationTokenBudget,
	updateOrganizationTokenBudget,
} from "#/api/queries/forkTokenBudget";
import type { Organization } from "#/api/typesGenerated";
import { ForkTokenBudgetSettings } from "./components/ForkTokenBudgetSettings";
import { useForkAgentSettingVisible } from "./useForkAgentSettingVisible";

type ForkTokenBudgetProps = {
	organization: Organization;
	canEdit: boolean;
};

/** Renders nothing unless useForkAgentSettingVisible allows it. */
export const ForkTokenBudget: React.FC<ForkTokenBudgetProps> = ({
	organization,
	canEdit,
}) => {
	const queryClient = useQueryClient();
	const isVisible = useForkAgentSettingVisible(
		organization.id,
		"fork-token-budget",
	);
	const settingQuery = useQuery({
		...organizationTokenBudget(organization.id),
		enabled: isVisible,
	});
	const saveMutation = useMutation(
		updateOrganizationTokenBudget(queryClient, organization.id),
	);

	if (!isVisible) {
		return null;
	}
	return (
		<div className="rounded-lg border border-solid border-border px-6 py-7">
			<ForkTokenBudgetSettings
				setting={settingQuery.data}
				isLoading={settingQuery.isLoading}
				loadError={settingQuery.error}
				canEdit={canEdit}
				onSave={saveMutation.mutate}
				isSaving={saveMutation.isPending}
				saveError={saveMutation.error}
			/>
		</div>
	);
};
