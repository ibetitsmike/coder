// This file is fork code: queries for the fork-model-preferences experiment.

import { mutationOptions, type QueryClient, queryOptions } from "react-query";
import {
	getChatModelPreferences,
	updateChatModelPreference,
} from "#/api/forkChatModelPreferences";
import type { ChatModelPreferenceValue } from "#/api/typesGenerated";

export const chatModelPreferencesKey = (organizationId: string) =>
	["chats", "fork-model-preferences", organizationId] as const;

export const chatModelPreferences = (organizationId: string) =>
	queryOptions({
		queryKey: chatModelPreferencesKey(organizationId),
		queryFn: ({ signal }) => getChatModelPreferences(organizationId, signal),
	});

type UpdateChatModelPreferenceVariables = {
	organizationId: string;
	modelId: string;
	preference: ChatModelPreferenceValue;
};

/**
 * Sets one model's preference. The response is the stored list, so it goes
 * into the cache at once, before the refetch that every outcome runs.
 * The organization travels in the variables: a pending save keeps its own
 * organization even when the caller rerenders with another one.
 * All saves share one scope, so they run one at a time in click order and
 * the last click is the one that is stored.
 */
export const updateChatModelPreferenceMutation = (queryClient: QueryClient) =>
	mutationOptions({
		scope: { id: "fork-model-preferences" },
		mutationFn: ({
			organizationId,
			modelId,
			preference,
		}: UpdateChatModelPreferenceVariables) =>
			updateChatModelPreference(organizationId, modelId, { preference }),
		onSuccess: (preferences, { organizationId }) => {
			queryClient.setQueryData(
				chatModelPreferencesKey(organizationId),
				preferences,
			);
		},
		onSettled: (_data, _error, { organizationId }) =>
			queryClient.invalidateQueries({
				queryKey: chatModelPreferencesKey(organizationId),
			}),
	});
