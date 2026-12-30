// This file is fork code: query definitions for the fork-chat-recall
// experiment.

import {
	infiniteQueryOptions,
	mutationOptions,
	type QueryClient,
	queryOptions,
} from "react-query";
import {
	deleteOrganizationChatRecall,
	getChatRecallChats,
	getChatRecallExcerpts,
	getOrganizationChatRecall,
	updateChatRecallChat as putChatRecallChat,
	updateOrganizationChatRecall as putOrganizationChatRecall,
} from "#/api/forkChatRecall";
import type {
	ForkChatRecall,
	ForkChatRecallChats,
	ForkChatRecallSettings,
	UpdateForkChatRecallChatRequest,
} from "#/api/typesGenerated";
import type { UsePaginatedQueryOptions } from "#/hooks/usePaginatedQuery";

const chatRecallKey = ["chats", "fork-chat-recall"] as const;

export const organizationChatRecallKey = (organizationId: string) =>
	[...chatRecallKey, "organization", organizationId] as const;

const chatRecallChatsKey = [...chatRecallKey, "chats"] as const;

export const chatRecallChatsPageKey = (
	organizationId: string,
	pageNumber: number,
) => [...chatRecallChatsKey, organizationId, pageNumber] as const;

const allChatRecallExcerptsKey = [...chatRecallKey, "excerpts"] as const;

export const chatRecallExcerptsKey = (chatId: string) =>
	[...allChatRecallExcerptsKey, chatId] as const;

/** Fails with a 404 for users who cannot read the chat model configs. */
export const organizationChatRecall = (organizationId: string) =>
	queryOptions({
		queryKey: organizationChatRecallKey(organizationId),
		queryFn: ({ signal }) => getOrganizationChatRecall(organizationId, signal),
	});

const storeOrganizationChatRecall = async (
	queryClient: QueryClient,
	organizationId: string,
	recall: ForkChatRecall,
) => {
	const queryKey = organizationChatRecallKey(organizationId);
	// A refetch that started before the change would overwrite it.
	await queryClient.cancelQueries({ queryKey });
	queryClient.setQueryData(queryKey, recall);
	// The server deletes excerpts, or indexes them again.
	queryClient.removeQueries({ queryKey: allChatRecallExcerptsKey });
	void queryClient.invalidateQueries({
		queryKey: [...chatRecallChatsKey, organizationId],
	});
};

/** Turns recall on or changes its model, and stores the response. */
export const updateOrganizationChatRecall = (
	queryClient: QueryClient,
	organizationId: string,
) =>
	mutationOptions({
		mutationFn: (req: ForkChatRecallSettings) =>
			putOrganizationChatRecall(organizationId, req),
		onSuccess: (recall) =>
			storeOrganizationChatRecall(queryClient, organizationId, recall),
	});

/** Turns recall off, which deletes the index of the organization. */
export const turnOffOrganizationChatRecall = (
	queryClient: QueryClient,
	organizationId: string,
) =>
	mutationOptions({
		mutationFn: () => deleteOrganizationChatRecall(organizationId),
		onSuccess: () =>
			storeOrganizationChatRecall(queryClient, organizationId, {
				settings: null,
			}),
	});

/** The user's own indexed chats, and those they took out of the index. */
export const paginatedChatRecallChats = (
	organizationId: string,
): UsePaginatedQueryOptions<ForkChatRecallChats> => ({
	queryKey: ({ pageNumber }) =>
		chatRecallChatsPageKey(organizationId, pageNumber),
	queryFn: ({ limit, offset, signal }) =>
		getChatRecallChats(organizationId, { limit, offset }, signal),
});

const excerptsPageSize = 25;

/** A page shorter than the page size is the last one. */
export const chatRecallExcerpts = (chatId: string) =>
	infiniteQueryOptions({
		queryKey: chatRecallExcerptsKey(chatId),
		queryFn: ({ pageParam, signal }) =>
			getChatRecallExcerpts(
				chatId,
				{ limit: excerptsPageSize, offset: pageParam },
				signal,
			),
		initialPageParam: 0,
		getNextPageParam: (lastPage, pages) =>
			lastPage.length < excerptsPageSize
				? undefined
				: pages.length * excerptsPageSize,
	});

type UpdateChatRecallChatVariables = UpdateForkChatRecallChatRequest & {
	chatId: string;
};

/** Takes a chat out of the index or puts it back, and reloads the lists. */
export const updateChatRecallChat = (queryClient: QueryClient) =>
	mutationOptions({
		mutationFn: ({ chatId, removed }: UpdateChatRecallChatVariables) =>
			putChatRecallChat(chatId, { removed }),
		onSuccess: async (_data, { chatId }) => {
			queryClient.removeQueries({ queryKey: chatRecallExcerptsKey(chatId) });
			await queryClient.invalidateQueries({ queryKey: chatRecallChatsKey });
		},
	});
