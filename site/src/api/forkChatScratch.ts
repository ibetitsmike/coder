// This file is fork code: the fork-chat-scratch experiment's API calls live
// here so api.ts, an upstream file, stays unchanged.

import { API } from "./api";
import type { ForkWorkspaceActiveChats } from "./typesGenerated";

/**
 * Tells whether a chat other than excludeChatId is active on the workspace.
 * The answer is a boolean only, so it reveals nothing about chats the caller
 * cannot read. A workspace the caller cannot reach gets 404.
 */
export const getForkWorkspaceActiveChats = async (
	workspaceId: string,
	excludeChatId: string | undefined,
	signal?: AbortSignal,
): Promise<ForkWorkspaceActiveChats> => {
	const response = await API.getAxiosInstance().get<ForkWorkspaceActiveChats>(
		`/api/v2/chats/fork/workspaces/${workspaceId}/active-chats`,
		{
			params: excludeChatId ? { exclude_chat: excludeChatId } : undefined,
			signal,
		},
	);
	return response.data;
};
