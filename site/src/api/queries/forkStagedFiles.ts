import { queryOptions } from "react-query";
import { getForkChatStagedFiles } from "#/api/forkStagedFiles";
import type {
	ForkChatStagedFile,
	ForkChatStagedFileState,
} from "#/api/typesGenerated";

/**
 * Every reader of a chat's staged files shares this cache entry. Each
 * change to the files cancels a fetch of this key in flight and refetches
 * it, so no reader keeps a list from before the change.
 */
export const forkChatStagedFilesKey = (chatId: string) =>
	["chats", "fork-staged-files", chatId] as const;

let stagedFilesSequence = 0;

/**
 * Returns a number larger than any earlier one. A list whose requestSeq is
 * larger than the number taken when a change settled was requested after
 * it, so the list already shows the change.
 */
export const nextForkStagedFilesSeq = (): number => ++stagedFilesSequence;

/**
 * One fetch of a chat's staged files. requestSeq comes from
 * nextForkStagedFilesSeq when the fetch starts, from the same sequence that
 * numbers settled changes, so a list with a larger requestSeq than a change
 * was requested after that change and shows it.
 */
export type ForkChatStagedFilesList = {
	files: readonly ForkChatStagedFile[];
	requestSeq: number;
};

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
		queryFn: async ({ signal }): Promise<ForkChatStagedFilesList> => {
			const requestSeq = nextForkStagedFilesSeq();
			const files = await getForkChatStagedFiles(chatId, signal);
			return { files, requestSeq };
		},
		refetchInterval: ({ state }) => pollInterval(state.data?.files),
	});
