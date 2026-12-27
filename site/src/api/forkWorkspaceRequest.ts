// This file is fork code: the fork-workspace-reuse experiment's calls live
// here so api.ts, an upstream file, stays unchanged.

import { API } from "./api";
import type {
	ChatWorkspaceRequest,
	ChatWorkspaceRequestAnswer,
} from "./typesGenerated";

const requestPath = (chatId: string) =>
	`/api/v2/chats/fork/${chatId}/workspace-request`;

/** Returns null when the chat does not wait for an answer. */
export const getChatWorkspaceRequest = async (
	chatId: string,
	signal?: AbortSignal,
): Promise<ChatWorkspaceRequest | null> => {
	const response = await API.getAxiosInstance().get<ChatWorkspaceRequest | "">(
		requestPath(chatId),
		{ signal },
	);
	return response.data || null;
};

export const answerChatWorkspaceRequest = async (
	chatId: string,
	req: ChatWorkspaceRequestAnswer,
): Promise<void> => {
	await API.getAxiosInstance().post(`${requestPath(chatId)}/answer`, req);
};
