import { mutationOptions, type QueryClient, queryOptions } from "react-query";
import {
	answerChatWorkspaceRequest,
	getChatWorkspaceRequest,
} from "#/api/forkWorkspaceRequest";
import type { ChatWorkspaceRequestAnswer } from "#/api/typesGenerated";
import { invalidateChatEntity } from "./chats";

export const chatWorkspaceRequestRootKey = [
	"chats",
	"fork-workspace-request",
] as const;

export const chatWorkspaceRequestKey = (chatId: string) =>
	[...chatWorkspaceRequestRootKey, chatId] as const;

/**
 * The card is mounted only while the page sees the chat wait. Without a cache,
 * the next wait never shows an old request. A page that missed a turn sees no
 * change and keeps the card, so forkChatWatch.ts also refreshes this query.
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
