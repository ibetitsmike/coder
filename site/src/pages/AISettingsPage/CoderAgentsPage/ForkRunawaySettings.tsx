// This file is fork code: the fork-runaway-guard experiment's settings
// section, rendered after the upstream organization agent settings.

import { useMutation, useQuery, useQueryClient } from "react-query";
import {
	organizationRunawaySettings,
	updateOrganizationRunawaySettings,
} from "#/api/queries/forkRunawaySettings";
import type { Organization } from "#/api/typesGenerated";
import { ForkRunawaySettingsForm } from "./components/ForkRunawaySettingsForm";
import { useForkAgentSettingVisible } from "./useForkAgentSettingVisible";

type ForkRunawaySettingsProps = {
	organization: Organization;
	canEdit: boolean;
};

/**
 * Renders the organization's runaway settings when fork-runaway-guard is on
 * and the user can read the organization's chat model configs.
 */
export const ForkRunawaySettings: React.FC<ForkRunawaySettingsProps> = ({
	organization,
	canEdit,
}) => {
	const queryClient = useQueryClient();
	const isVisible = useForkAgentSettingVisible(
		organization.id,
		"fork-runaway-guard",
	);
	const settingsQuery = useQuery({
		...organizationRunawaySettings(organization.id),
		enabled: isVisible,
	});
	const saveMutation = useMutation(
		updateOrganizationRunawaySettings(queryClient, organization.id),
	);

	if (!isVisible) {
		return null;
	}
	return (
		<div className="rounded-lg border border-solid border-border px-6 py-7">
			<ForkRunawaySettingsForm
				settings={settingsQuery.data}
				isLoading={settingsQuery.isLoading}
				loadError={settingsQuery.error}
				canEdit={canEdit}
				onSave={saveMutation.mutate}
				isSaving={saveMutation.isPending}
				saveError={saveMutation.error}
			/>
		</div>
	);
};
