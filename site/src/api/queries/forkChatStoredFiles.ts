import { queryOptions } from "react-query";
import { getForkChatStoredFilesConfig } from "#/api/forkChatStoredFiles";

export const forkChatStoredFilesConfigKey = [
	"chats",
	"fork-stored-files",
] as const;

/** The largest file that a user can attach when the model cannot read it. */
export const forkChatStoredFilesConfig = () =>
	queryOptions({
		queryKey: forkChatStoredFilesConfigKey,
		queryFn: ({ signal }) => getForkChatStoredFilesConfig(signal),
	});
