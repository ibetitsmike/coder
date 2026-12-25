// This file is fork code: the fork-chat-recall experiment's chat recall
// section, rendered after the upstream organization agent settings.

import { useMutation, useQuery, useQueryClient } from "react-query";
import { getErrorMessage } from "#/api/errors";
import { aiProvidersList } from "#/api/queries/aiProviders";
import {
	organizationChatRecall,
	turnOffOrganizationChatRecall,
	updateOrganizationChatRecall,
} from "#/api/queries/forkChatRecall";
import type { Organization } from "#/api/typesGenerated";
import { toast } from "#/components/Toaster/toast";
import { ForkChatRecallSettings } from "./components/ForkChatRecallSettings";
import { useForkAgentSettingVisible } from "./useForkAgentSettingVisible";

type ForkChatRecallProps = {
	organization: Organization;
	canEdit: boolean;
};

/** Renders nothing unless useForkAgentSettingVisible allows it. */
export const ForkChatRecall: React.FC<ForkChatRecallProps> = ({
	organization,
	canEdit,
}) => {
	const queryClient = useQueryClient();
	const isVisible = useForkAgentSettingVisible(
		organization.id,
		"fork-chat-recall",
	);
	const recallQuery = useQuery({
		...organizationChatRecall(organization.id),
		enabled: isVisible,
	});
	const providersQuery = useQuery({ ...aiProvidersList(), enabled: isVisible });
	const saveMutation = useMutation(
		updateOrganizationChatRecall(queryClient, organization.id),
	);
	const turnOffMutation = useMutation({
		...turnOffOrganizationChatRecall(queryClient, organization.id),
		onError: (error) => {
			toast.error(getErrorMessage(error, "Failed to turn off chat recall."));
		},
	});

	if (!isVisible) {
		return null;
	}
	return (
		<div className="rounded-lg border px-6 py-7">
			<ForkChatRecallSettings
				recall={recallQuery.data}
				providers={providersQuery.data}
				isLoading={recallQuery.isLoading || providersQuery.isLoading}
				loadError={recallQuery.error ?? providersQuery.error}
				canEdit={canEdit}
				onSave={saveMutation.mutate}
				isSaving={saveMutation.isPending}
				saveError={saveMutation.error}
				onTurnOff={(options) =>
					turnOffMutation.mutate(undefined, {
						...options,
						onSuccess: () => {
							// An earlier failed save no longer applies.
							saveMutation.reset();
							options.onSuccess?.();
						},
					})
				}
				isTurningOff={turnOffMutation.isPending}
			/>
		</div>
	);
};
