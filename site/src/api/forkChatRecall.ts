// This file is fork code: the fork-chat-recall experiment's API calls.

import { API } from "./api";
import type {
	ForkChatRecall,
	ForkChatRecallChats,
	ForkChatRecallExcerpt,
	ForkChatRecallSettings,
	Pagination,
	UpdateForkChatRecallChatRequest,
} from "./typesGenerated";

type Page = Required<Pick<Pagination, "limit" | "offset">>;

/** Gets the recall setting. Its `settings` are null while recall is off. */
export const getOrganizationChatRecall = async (
	organizationId: string,
	signal?: AbortSignal,
): Promise<ForkChatRecall> => {
	const response = await API.getAxiosInstance().get<ForkChatRecall>(
		`/api/v2/chats/fork/organizations/${organizationId}/recall`,
		{ signal },
	);
	return response.data;
};

/** Turns recall on, or changes its embedding model. */
export const updateOrganizationChatRecall = async (
	organizationId: string,
	req: ForkChatRecallSettings,
): Promise<ForkChatRecall> => {
	const response = await API.getAxiosInstance().put<ForkChatRecall>(
		`/api/v2/chats/fork/organizations/${organizationId}/recall`,
		req,
	);
	return response.data;
};

/** Turns recall off and deletes the index of the organization. */
export const deleteOrganizationChatRecall = async (
	organizationId: string,
): Promise<void> => {
	await API.getAxiosInstance().delete(
		`/api/v2/chats/fork/organizations/${organizationId}/recall`,
	);
};

/** The user's own chats in the index, and those they took out of it. */
export const getChatRecallChats = async (
	organizationId: string,
	page: Page,
	signal?: AbortSignal,
): Promise<ForkChatRecallChats> => {
	const response = await API.getAxiosInstance().get<ForkChatRecallChats>(
		`/api/v2/chats/fork/organizations/${organizationId}/recall/chats`,
		{ params: page, signal },
	);
	return response.data;
};

/** Gets a page of the stored excerpts of a chat, in conversation order. */
export const getChatRecallExcerpts = async (
	chatId: string,
	page: Page,
	signal?: AbortSignal,
): Promise<ForkChatRecallExcerpt[]> => {
	const response = await API.getAxiosInstance().get<ForkChatRecallExcerpt[]>(
		`/api/v2/chats/fork/${chatId}/recall`,
		{ params: page, signal },
	);
	return response.data;
};

/** Takes a chat out of the index, which deletes its excerpts, or back in. */
export const updateChatRecallChat = async (
	chatId: string,
	req: UpdateForkChatRecallChatRequest,
): Promise<void> => {
	await API.getAxiosInstance().put(`/api/v2/chats/fork/${chatId}/recall`, req);
};
