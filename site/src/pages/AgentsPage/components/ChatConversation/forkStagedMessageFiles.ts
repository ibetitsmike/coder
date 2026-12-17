// This file is fork code for the fork-staged-attachments experiment.

import type { ChatForkStagedFilePart, ChatMessage } from "#/api/typesGenerated";

/** A staged file part of a sent message, with the ID of its file. */
export type ForkStagedMessageFilePart = ChatForkStagedFilePart & {
	file_id: string;
};

/** The staged files that a user message holds, and the chat they belong to. */
export type ForkStagedMessageFilesState = {
	chatId: string;
	parts: readonly ForkStagedMessageFilePart[];
};

/**
 * Returns the staged files of a user message, or undefined when it holds
 * none.
 */
export const getForkStagedMessageFiles = (
	message: ChatMessage,
): ForkStagedMessageFilesState | undefined => {
	if (message.role !== "user") {
		return undefined;
	}
	const parts = (message.content ?? []).filter(
		(part): part is ForkStagedMessageFilePart =>
			part.type === "fork-staged-file" && Boolean(part.file_id),
	);
	return parts.length > 0 ? { chatId: message.chat_id, parts } : undefined;
};
