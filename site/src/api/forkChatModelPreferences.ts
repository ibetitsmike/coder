// This file is fork code: the fork-model-preferences experiment's API calls.

import { API } from "./api";
import type {
	ChatModelPreference,
	UpdateChatModelPreferenceRequest,
} from "./typesGenerated";

export const getChatModelPreferences = async (
	organizationId: string,
	signal?: AbortSignal,
): Promise<ChatModelPreference[]> => {
	const response = await API.getAxiosInstance().get<ChatModelPreference[]>(
		`/api/v2/chats/fork/organizations/${organizationId}/model-preferences`,
		{ signal },
	);
	return response.data;
};

/** Sets one model's preference and returns every preference of the caller. */
export const updateChatModelPreference = async (
	organizationId: string,
	modelId: string,
	req: UpdateChatModelPreferenceRequest,
): Promise<ChatModelPreference[]> => {
	const response = await API.getAxiosInstance().put<ChatModelPreference[]>(
		`/api/v2/chats/fork/organizations/${organizationId}/model-preferences/${modelId}`,
		req,
	);
	return response.data;
};
