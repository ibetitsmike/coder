import { mutationOptions, type QueryClient, queryOptions } from "react-query";
import {
	getForkChatStoredFilesConfig,
	updateForkChatStoredFilesConfig as putForkChatStoredFilesConfig,
} from "#/api/forkChatStoredFiles";
import type { ForkChatStoredFilesConfig } from "#/api/typesGenerated";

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

export const updateForkChatStoredFilesConfig = (queryClient: QueryClient) =>
	mutationOptions({
		mutationFn: putForkChatStoredFilesConfig,
		onSuccess: async (_, req: ForkChatStoredFilesConfig) => {
			const queryKey = forkChatStoredFilesConfigKey;
			// A refetch that started before the save would overwrite it.
			await queryClient.cancelQueries({ queryKey });
			queryClient.setQueryData(queryKey, req);
		},
	});
