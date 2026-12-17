// This file is fork code for the fork-staged-attachments experiment.

import type {
	ChatForkStagedFilePart,
	ChatMessage,
	ForkChatStagedFile,
} from "#/api/typesGenerated";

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

/** Whether the chat's staged files list loads, failed, or loaded. */
export type ForkStagedFilesListState = "loading" | "error" | "loaded";

/**
 * A retry of the delivery of a failed staged file: in flight, or refused
 * with the error the server gave.
 */
export type ForkStagedFileRetry =
	| { status: "pending" }
	| { status: "error"; error: string };

/**
 * What the chip of a staged file of a sent message shows. Only a delivered
 * file has a path; every other file shows a status. canRetry is set for a
 * failed file that no retry is in flight for.
 */
export type ForkStagedMessageFileView =
	| {
			kind: "delivered";
			id: string;
			name: string;
			path: string;
			size: number;
	  }
	| {
			kind: "status";
			id: string;
			name: string;
			status: string;
			tone: "waiting" | "busy" | "error" | "gone";
			canRetry: boolean;
	  };

const statusOf = (
	file: ForkChatStagedFile | undefined,
	listState: ForkStagedFilesListState,
	retry: ForkStagedFileRetry | undefined,
): {
	status: string;
	tone: "waiting" | "busy" | "error" | "gone";
	canRetry: boolean;
} => {
	if (!file) {
		switch (listState) {
			case "loading":
				return { status: "Checking status", tone: "busy", canRetry: false };
			case "error":
				return {
					status: "Status unavailable",
					tone: "waiting",
					canRetry: false,
				};
			case "loaded":
				return { status: "No longer staged", tone: "gone", canRetry: false };
		}
	}
	switch (file.state) {
		case "delivering":
			return {
				status: "Copying to the workspace",
				tone: "busy",
				canRetry: false,
			};
		case "failed":
			if (retry?.status === "pending") {
				return { status: "Retrying", tone: "busy", canRetry: false };
			}
			return {
				status:
					(retry?.status === "error" && retry.error) ||
					file.error ||
					"Copying to the workspace failed",
				tone: "error",
				canRetry: true,
			};
		default:
			return {
				status: "Waiting for a workspace",
				tone: "waiting",
				canRetry: false,
			};
	}
};

/**
 * Returns what the chip of each staged file of a sent message shows. files
 * holds the chat's staged files by ID, and is unset until the list loaded.
 * retries holds the retries of failed files by file ID; a retry counts only
 * while the list still shows its file as failed.
 */
export const getForkStagedMessageFileViews = (
	parts: readonly ForkStagedMessageFilePart[],
	files: ReadonlyMap<string, ForkChatStagedFile> | undefined,
	listState: ForkStagedFilesListState,
	retries?: ReadonlyMap<string, ForkStagedFileRetry>,
): ForkStagedMessageFileView[] =>
	parts.map((part) => {
		const file = files?.get(part.file_id);
		const name = part.name || file?.name || "Staged file";
		if (file?.state === "delivered" && file.delivered_path) {
			return {
				kind: "delivered",
				id: part.file_id,
				name,
				path: file.delivered_path,
				size: file.size_bytes,
			};
		}
		return {
			kind: "status",
			id: part.file_id,
			name,
			...statusOf(file, listState, retries?.get(part.file_id)),
		};
	});
