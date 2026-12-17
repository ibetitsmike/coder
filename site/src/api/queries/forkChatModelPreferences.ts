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
	modelId: string;
	preference: ChatModelPreferenceValue;
};

/**
 * Sets one model's preference. The response is the stored list, so it goes
 * into the cache at once, before the refetch that every outcome runs.
 */
export const updateChatModelPreferenceMutation = (
	queryClient: QueryClient,
	organizationId: string,
) =>
	mutationOptions({
		mutationFn: ({ modelId, preference }: UpdateChatModelPreferenceVariables) =>
			updateChatModelPreference(organizationId, modelId, { preference }),
		onSuccess: (preferences) => {
			queryClient.setQueryData(
				chatModelPreferencesKey(organizationId),
				preferences,
			);
		},
		onSettled: () =>
			queryClient.invalidateQueries({
				queryKey: chatModelPreferencesKey(organizationId),
			}),
	});
