import { API } from "./api";
import type { ForkChatStoredFilesConfig } from "./typesGenerated";

// This file is fork code: the calls of the fork-chat-stored-files experiment.

export const getForkChatStoredFilesConfig = async (
	signal?: AbortSignal,
): Promise<ForkChatStoredFilesConfig> => {
	const response = await API.getAxiosInstance().get<ForkChatStoredFilesConfig>(
		"/api/v2/chats/fork/config/stored-files",
		{ signal },
	);
	return response.data;
};

export const updateForkChatStoredFilesConfig = async (
	req: ForkChatStoredFilesConfig,
): Promise<void> => {
	await API.getAxiosInstance().put(
		"/api/v2/chats/fork/config/stored-files",
		req,
	);
};
