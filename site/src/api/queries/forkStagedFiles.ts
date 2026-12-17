import { queryOptions } from "react-query";
import { getForkChatStagedFiles } from "#/api/forkStagedFiles";
import type {
	ForkChatStagedFile,
	ForkChatStagedFileState,
} from "#/api/typesGenerated";

/** Query key for a chat's staged files. */
export const forkChatStagedFilesKey = (chatId: string) =>
	["chats", "fork-staged-files", chatId] as const;

// A file in one of these states waits for a workspace and changes without
// any action of the user. An uploading row is left out: the browser that
// streams it already knows its progress, and an interrupted one only waits
// for the purge.
const waitingStates: readonly ForkChatStagedFileState[] = ["queued", "pending"];

const pollInterval = (files: readonly ForkChatStagedFile[] | undefined) => {
	if (files?.some((file) => file.state === "delivering")) {
		return 2_000;
	}
	if (files?.some((file) => waitingStates.includes(file.state))) {
		return 10_000;
	}
	return false;
};

/**
 * Query options for a chat's staged files. The server keeps them across
 * reloads, so the list restores the composer chips and the delivery status.
 */
export const forkChatStagedFiles = (chatId: string) =>
	queryOptions({
		queryKey: forkChatStagedFilesKey(chatId),
		queryFn: ({ signal }) => getForkChatStagedFiles(chatId, signal),
		refetchInterval: ({ state }) => pollInterval(state.data),
	});
