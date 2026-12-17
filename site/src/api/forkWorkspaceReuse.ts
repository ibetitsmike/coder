// This file is fork code: the fork-workspace-reuse experiment's API calls
// live here so api.ts, an upstream file, stays unchanged.

import { API } from "./api";
import type {
	ForkChatWorkspaceAttachmentRequest,
	ForkDecideWorkspaceAttachmentRequest,
} from "./typesGenerated";

/** Fetches the requests of a chat to attach an existing workspace. */
export const getChatWorkspaceAttachments = async (
	chatId: string,
	signal?: AbortSignal,
): Promise<ForkChatWorkspaceAttachmentRequest[]> => {
	const response = await API.getAxiosInstance().get<
		ForkChatWorkspaceAttachmentRequest[]
	>(`/api/v2/chats/fork/${chatId}/workspace-attachments`, { signal });
	return response.data;
};

/**
 * Approves or declines a pending attachment request. The server checks the
 * workspace again before it attaches it.
 */
export const decideChatWorkspaceAttachment = async (
	chatId: string,
	req: ForkDecideWorkspaceAttachmentRequest,
): Promise<ForkChatWorkspaceAttachmentRequest> => {
	const response =
		await API.getAxiosInstance().post<ForkChatWorkspaceAttachmentRequest>(
			`/api/v2/chats/fork/${chatId}/workspace-attachments`,
			req,
		);
	return response.data;
};
