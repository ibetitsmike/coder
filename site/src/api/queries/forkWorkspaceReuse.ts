import { mutationOptions, type QueryClient, queryOptions } from "react-query";
import {
	decideChatWorkspaceAttachment,
	getChatWorkspaceAttachments,
} from "#/api/forkWorkspaceReuse";
import type { ForkDecideWorkspaceAttachmentRequest } from "#/api/typesGenerated";
import { invalidateChatEntity } from "./chats";
import { forkPanelResyncInterval } from "./forkPanelResync";

/** Query key for the workspace attachment requests of a chat. */
export const chatWorkspaceAttachmentsKey = (chatId: string) =>
	["chats", "fork-workspace-attachments", chatId] as const;

/** Query options for the workspace attachment requests of a chat. */
export const chatWorkspaceAttachments = (chatId: string) =>
	queryOptions({
		queryKey: chatWorkspaceAttachmentsKey(chatId),
		queryFn: ({ signal }) => getChatWorkspaceAttachments(chatId, signal),
		refetchInterval: forkPanelResyncInterval,
	});

/**
 * Answers a pending attachment request, then reloads the requests and the
 * chat, whose workspace an approval sets.
 */
export const decideChatWorkspaceAttachmentMutation = (
	queryClient: QueryClient,
	chatId: string,
) =>
	mutationOptions({
		mutationFn: (req: ForkDecideWorkspaceAttachmentRequest) =>
			decideChatWorkspaceAttachment(chatId, req),
		onSettled: () => {
			void invalidateChatEntity(queryClient, chatId);
			void queryClient.invalidateQueries({
				queryKey: chatWorkspaceAttachmentsKey(chatId),
			});
		},
	});
