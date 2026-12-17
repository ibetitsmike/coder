// This file is fork code: the fork-model-preferences experiment's hook for the
// chat composer, kept here so AgentChatInput only passes its result on to
// ModelSelector.

import { useMutation, useQuery, useQueryClient } from "react-query";
import { getErrorMessage } from "#/api/errors";
import {
	chatModelPreferences,
	updateChatModelPreferenceMutation,
} from "#/api/queries/forkChatModelPreferences";
import type { ChatModelPreferenceValue } from "#/api/typesGenerated";
import { toast } from "#/components/Toaster/toast";
import type { ForkModelPreferences } from "#/modules/aiModels/ForkModelPreferences";
import { useForkExperiment } from "./ChatElements/tools/forkToolUtils";

/**
 * Returns the caller's model preferences in the organization for
 * ModelSelector, or undefined while the experiment is off, the organization
 * is unknown or the preferences have not loaded, so the picker then shows
 * every model as before.
 */
export const useForkModelPreferences = (
	organizationId: string | undefined,
): ForkModelPreferences | undefined => {
	const isEnabled =
		useForkExperiment("fork-model-preferences") && !!organizationId;
	const queryClient = useQueryClient();
	const query = useQuery({
		...chatModelPreferences(organizationId ?? ""),
		enabled: isEnabled,
	});
	const mutation = useMutation({
		...updateChatModelPreferenceMutation(queryClient),
		onError: (error) => {
			toast.error(
				getErrorMessage(error, "Failed to save the model preference."),
			);
		},
	});
	if (!isEnabled || !organizationId || !query.data) {
		return undefined;
	}
	return {
		values: new Map(query.data.map((pref) => [pref.model_id, pref.preference])),
		onChange: (modelId: string, preference: ChatModelPreferenceValue) =>
			mutation.mutate({ organizationId, modelId, preference }),
	};
};
