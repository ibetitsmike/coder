import { queryOptions } from "react-query";
import { getErrorStatus } from "#/api/errors";
import { getChatNestedCalls } from "#/api/forkChatNestedCalls";
import type { ChatNestedCall } from "#/api/typesGenerated";

/** The calls of the messages from minMessageId on and before beforeMessageId. */
type NestedCallWindow = {
	minMessageId: number;
	beforeMessageId?: number;
};

/** The viewer lost access, or the server does not have the route. */
export const isNestedCallsUnavailable = (error: unknown): boolean => {
	const status = getErrorStatus(error);
	return status === 403 || status === 404;
};

/** Query options for every nested call of a window of messages. */
export const chatNestedCalls = (chatId: string, window: NestedCallWindow) =>
	queryOptions({
		queryKey: ["chats", "fork-nested-calls", chatId, window] as const,
		queryFn: async ({ signal }) => {
			let page = await getChatNestedCalls(
				chatId,
				{
					min_message_id: window.minMessageId,
					before_message_id: window.beforeMessageId,
				},
				signal,
			);
			const { cursor } = page;
			const calls: ChatNestedCall[] = [...page.calls];
			while (page.next_page) {
				page = await getChatNestedCalls(
					chatId,
					{ page: page.next_page },
					signal,
				);
				calls.push(...page.calls);
			}
			return { cursor, calls };
		},
		retry: (failureCount, error) =>
			failureCount < 3 && !isNestedCallsUnavailable(error),
		// The watch socket brings every later change.
		staleTime: Number.POSITIVE_INFINITY,
		// A revisited chat must read again: access may be gone, and the watch
		// was closed.
		gcTime: 0,
	});
