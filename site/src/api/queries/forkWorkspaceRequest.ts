import { mutationOptions, type QueryClient, queryOptions } from "react-query";
import {
	answerChatWorkspaceRequest,
	getChatWorkspaceRequest,
} from "#/api/forkWorkspaceRequest";
import type { ChatWorkspaceRequestAnswer } from "#/api/typesGenerated";
import { invalidateChatEntity } from "./chats";

export const chatWorkspaceRequestKey = (chatId: string) =>
	["chats", "fork-workspace-request", chatId] as const;

/**
 * The card is mounted only while the chat waits, and every end of a request
 * starts a turn. Without a cache, the next wait never shows an old request.
 */
export const chatWorkspaceRequest = (chatId: string) =>
	queryOptions({
		queryKey: chatWorkspaceRequestKey(chatId),
		queryFn: ({ signal }) => getChatWorkspaceRequest(chatId, signal),
		gcTime: 0,
	});

export const answerWorkspaceRequest = (
	queryClient: QueryClient,
	chatId: string,
) =>
	mutationOptions({
		mutationKey: chatWorkspaceRequestKey(chatId),
		mutationFn: (req: ChatWorkspaceRequestAnswer) =>
			answerChatWorkspaceRequest(chatId, req),
		onSettled: () => {
			void invalidateChatEntity(queryClient, chatId);
			return queryClient.invalidateQueries({
				queryKey: chatWorkspaceRequestKey(chatId),
			});
		},
	});
