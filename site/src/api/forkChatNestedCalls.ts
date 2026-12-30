// This file is fork code: the API calls of the nested call journal live here
// so api.ts, an upstream file, stays unchanged.

import { OneWayWebSocket } from "#/utils/OneWayWebSocket";
import { API, SessionTokenCookie } from "./api";
import type {
	ChatNestedCallEvent,
	ChatNestedCallSnapshot,
} from "./typesGenerated";

/** The most calls the server returns in a page. */
const PAGE_LIMIT = 200;

/** A page takes no bounds: its token keeps those of the first page. */
type ChatNestedCallsParams =
	| { min_message_id: number; before_message_id?: number }
	| { page: string };

/** Fetches a page of the calls that bash commands of the chat made. */
export const getChatNestedCalls = async (
	chatId: string,
	params: ChatNestedCallsParams,
	signal: AbortSignal,
): Promise<ChatNestedCallSnapshot> => {
	const response = await API.getAxiosInstance().get<ChatNestedCallSnapshot>(
		`/api/v2/chats/fork/${chatId}/nested-calls`,
		{ params: { ...params, limit: PAGE_LIMIT }, signal },
	);
	return response.data;
};

/** Streams the nested call events of the chat after a cursor, in order. */
export const watchChatNestedCalls = (
	chatId: string,
	after: number,
): OneWayWebSocket<ChatNestedCallEvent> => {
	const searchParams: Record<string, string> = { after: after.toString() };
	const token = API.getSessionToken();
	if (token) {
		searchParams[SessionTokenCookie] = token;
	}
	return new OneWayWebSocket({
		apiRoute: `/api/v2/chats/fork/${chatId}/nested-calls/watch`,
		searchParams,
	});
};
