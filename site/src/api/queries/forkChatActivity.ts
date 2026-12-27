// This file is fork code: it keeps the last known fork_activity of each chat.

import { type QueryClient, queryOptions, skipToken } from "react-query";
import type {
	Chat,
	ForkChatActivity,
	ForkChatActivityUpdate,
} from "#/api/typesGenerated";

type ActivityEntry = {
	activity: ForkChatActivity;
	/** When the client got the event, or started the request, of the value. */
	order: number;
	/** The server's read time of the last event. */
	readAt?: string;
};
/** The last known activity of each chat, by chat ID. */
export type ActivityEntries = Readonly<Record<string, ActivityEntry>>;

/** The key of the cache entry that holds the ActivityEntries. */
export const forkChatActivitiesKey = ["chats", "fork-activity"] as const;

/** Reads the last known activity of every chat from the cache, without a request. */
export const forkChatActivities = () =>
	queryOptions<ActivityEntries>({
		queryKey: forkChatActivitiesKey,
		queryFn: skipToken,
		gcTime: Number.POSITIVE_INFINITY,
	});

/** Reads the last known activity of a chat from the cache, without a request. */
export const forkChatActivity = (chatId: string) =>
	queryOptions<ActivityEntries, Error, ForkChatActivity | undefined>({
		queryKey: forkChatActivitiesKey,
		queryFn: skipToken,
		gcTime: Number.POSITIVE_INFINITY,
		select: (entries) => entries[chatId]?.activity,
	});

/** Returns the root chats, each followed by its descendants. */
export const withDescendants = (roots: readonly Chat[]) =>
	roots.flatMap((root) => [root, ...(root.children ?? [])]);

let lastOrder = 0;
/** Returns the next number in the order of events and request starts. */
export const nextForkChatActivityOrder = () => ++lastOrder;

/** Stores the values, except where isOutdated says that the entry is newer. */
export const recordForkChatActivity = (
	queryClient: QueryClient,
	updates: readonly ForkChatActivityUpdate[],
	{ order, readAt }: Omit<ActivityEntry, "activity">,
	isOutdated: (entry: ActivityEntry) => boolean,
) => {
	if (updates.length === 0) {
		return;
	}
	queryClient.setQueryData<ActivityEntries>(
		forkChatActivitiesKey,
		(entries = {}) => {
			const next = { ...entries };
			for (const { chat_id, activity } of updates) {
				const entry = entries[chat_id];
				if (!entry || !isOutdated(entry)) {
					next[chat_id] = { activity, order, readAt: readAt ?? entry?.readAt };
				}
			}
			return next;
		},
	);
};

/**
 * Wraps the query function of a chat request to keep the activity in its
 * response. A response has no read time, so its value loses to an event that
 * arrived, and to a request that started, after this request started.
 */
export const withForkChatActivity =
	<TContext extends { client: QueryClient }, T extends Chat | Chat[]>(
		queryFn: (context: TContext) => Promise<T>,
	) =>
	async (context: TContext): Promise<T> => {
		const order = nextForkChatActivityOrder();
		const response = await queryFn(context);
		const roots: Chat[] = Array.isArray(response) ? response : [response];
		recordForkChatActivity(
			context.client,
			withDescendants(roots).flatMap(({ id, fork_activity }) =>
				fork_activity ? [{ chat_id: id, activity: fork_activity }] : [],
			),
			{ order },
			(entry) => entry.order > order,
		);
		return response;
	};
