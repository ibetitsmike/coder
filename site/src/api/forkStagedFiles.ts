// This file is fork code: the fork-staged-attachments experiment's API calls
// live here so api.ts, an upstream file, stays unchanged.

import { API } from "./api";
import type { ForkChatStagedFile } from "./typesGenerated";

/**
 * Stages a file for a chat that has no usable workspace yet. The server
 * holds the bytes and copies them into the workspace once the chat has one.
 * onProgress gets the fraction of bytes sent, from 0 to 1.
 */
export const uploadForkChatStagedFile = async (
	chatId: string,
	file: File,
	options: { signal?: AbortSignal; onProgress?: (fraction: number) => void },
): Promise<ForkChatStagedFile> => {
	const response = await API.getAxiosInstance().post<ForkChatStagedFile>(
		`/api/v2/chats/fork/${chatId}/staged-files`,
		file,
		{
			headers: {
				"Content-Type": file.type || "application/octet-stream",
				"Content-Disposition": `attachment; filename="file"; filename*=UTF-8''${encodeURIComponent(file.name)}`,
			},
			signal: options.signal,
			onUploadProgress: (event) => {
				if (event.total) {
					options.onProgress?.(event.loaded / event.total);
				}
			},
		},
	);
	return response.data;
};

/** Lists the chat's staged files with their state, oldest first. */
export const getForkChatStagedFiles = async (
	chatId: string,
	signal?: AbortSignal,
): Promise<ForkChatStagedFile[]> => {
	const response = await API.getAxiosInstance().get<ForkChatStagedFile[]>(
		`/api/v2/chats/fork/${chatId}/staged-files`,
		{ signal },
	);
	return response.data;
};

/**
 * Cancels a staged file and releases its bytes. The server refuses a file
 * that is being delivered.
 */
export const deleteForkChatStagedFile = async (
	chatId: string,
	stagedFileId: string,
): Promise<void> => {
	await API.getAxiosInstance().delete(
		`/api/v2/chats/fork/${chatId}/staged-files/${stagedFileId}`,
	);
};
