import { useEffect, useRef, useState } from "react";
import { type UseQueryResult, useQueries, useQueryClient } from "react-query";
import { watchChatNestedCalls } from "#/api/forkChatNestedCalls";
import {
	chatNestedCalls,
	isNestedCallsUnavailable,
} from "#/api/queries/forkChatNestedCalls";
import type * as TypesGen from "#/api/typesGenerated";
import { createReconnectingWebSocket } from "#/utils/reconnectingWebSocket";
import { isActiveChatStatus } from "./chatStore";
import {
	getBashCallKey,
	getNestedToolsByCall,
	type NestedToolsByCall,
} from "./forkNestedTools";
import { refreshAfterWorkspaceEvent } from "./forkWorkspaceRefresh";

/**
 * How long a watch stays open after the last reason for it. The server reads
 * new events every second, so this covers its last reads.
 */
const WATCH_LINGER_MS = 5_000;

/** A shorter drop catches up before the reader misses anything. */
const WATCH_PAUSED_NOTICE_MS = 10_000;

/** Whether the server ran part as a bash call, so it can have nested calls. */
const isBashCall = (
	part: TypesGen.ChatMessagePart,
): part is TypesGen.ChatToolCallPart =>
	part.type === "tool-call" &&
	part.tool_name === "bash" &&
	!part.provider_executed;

const getOldestBashMessageId = (messages: readonly TypesGen.ChatMessage[]) =>
	messages.find(({ content }) => content?.some(isBashCall))?.id;

const hasOpenNestedCall = (
	messages: readonly TypesGen.ChatMessage[],
	nestedTools: NestedToolsByCall,
): boolean =>
	messages.some(({ id, content }) =>
		content?.some(
			(part) =>
				isBashCall(part) &&
				nestedTools
					.get(getBashCallKey(id, part.tool_call_id ?? ""))
					?.some(({ status }) => status === "running"),
		),
	);

/**
 * Folds copies of the calls by request ID. The highest seq wins, so the order
 * of the copies does not matter.
 */
const foldNestedCalls = (
	...sources: readonly Iterable<TypesGen.ChatNestedCall>[]
): ReadonlyMap<string, TypesGen.ChatNestedCall> => {
	const byID = new Map<string, TypesGen.ChatNestedCall>();
	for (const source of sources) {
		for (const call of source) {
			const id = call.key.request_id;
			const known = byID.get(id);
			if (!known || known.seq < call.seq) {
				byID.set(id, call);
			}
		}
	}
	return byID;
};

type Snapshot = Pick<TypesGen.ChatNestedCallSnapshot, "cursor" | "calls">;

/**
 * A retry clears the query's error until it ends, so a read without data that
 * ever failed counts as failed until it has data.
 */
const hasReadFailed = ({
	data,
	error,
	errorUpdateCount,
}: UseQueryResult<Snapshot>): boolean =>
	data === undefined &&
	errorUpdateCount > 0 &&
	!isNestedCallsUnavailable(error);

const combineReads = (results: UseQueryResult<Snapshot>[]) => {
	const failed = results.filter(hasReadFailed);
	return {
		snapshots: results.map(({ data }) => data),
		hasFailed: failed.length > 0,
		error: failed.find(({ error }) => error)?.error,
		isRetrying: failed.some(({ isFetching }) => isFetching),
		retry: () => {
			for (const { refetch } of failed) {
				void refetch();
			}
		},
	};
};

const mergeNestedTools = (
	snapshots: readonly (Snapshot | undefined)[],
	watchedCalls: ReadonlyMap<string, TypesGen.ChatNestedCall>,
	mcpServers: readonly TypesGen.MCPServerConfig[],
): NestedToolsByCall =>
	getNestedToolsByCall(
		foldNestedCalls(
			...snapshots.map((snapshot) => snapshot?.calls ?? []),
			watchedCalls.values(),
		).values(),
		mcpServers,
	);

export type UseForkNestedCallsOptions = {
	chatId: string | undefined;
	chatStatus: TypesGen.ChatStatus | null;
	messages: readonly TypesGen.ChatMessage[];
	mcpServers: readonly TypesGen.MCPServerConfig[];
};

type ForkNestedCallsState = {
	nestedTools: NestedToolsByCall;
	/** The watch is down for so long that open calls may look stale. */
	isWatchPaused: boolean;
	hasFailed: boolean;
	/** Why a read failed. It is empty while the read runs again. */
	error: unknown;
	isRetrying: boolean;
	onRetry: () => void;
};

/**
 * Reads the calls that the loaded bash calls made, and follows them while the
 * chat is active or one of them is open. A chat without a bash call sends no
 * request. The caller remounts for another chat.
 */
export const useForkNestedCalls = ({
	chatId = "",
	chatStatus,
	messages,
	mcpServers,
}: UseForkNestedCallsOptions): ForkNestedCallsState => {
	const queryClient = useQueryClient();
	// The oldest message of each read, newest first. Older history adds a read
	// of the messages before the last one.
	const [lowerBounds, setLowerBounds] = useState<readonly number[]>([]);
	const oldestMessageId = getOldestBashMessageId(messages);
	const lowestBound = lowerBounds.at(-1) ?? Number.POSITIVE_INFINITY;
	if (chatId && oldestMessageId && oldestMessageId < lowestBound) {
		setLowerBounds([...lowerBounds, oldestMessageId]);
	}
	const { snapshots, retry, ...readState } = useQueries({
		queries: lowerBounds.map((minMessageId, index) =>
			chatNestedCalls(chatId, {
				minMessageId,
				beforeMessageId: lowerBounds[index - 1],
			}),
		),
		combine: combineReads,
	});

	const [watchedCalls, setWatchedCalls] = useState<
		ReadonlyMap<string, TypesGen.ChatNestedCall>
	>(new Map());
	const nestedTools = mergeNestedTools(snapshots, watchedCalls, mcpServers);

	const isWatchWanted =
		isActiveChatStatus(chatStatus) || hasOpenNestedCall(messages, nestedTools);
	const [isWatchHeld, setIsWatchHeld] = useState(false);
	const [isConnected, setIsConnected] = useState(false);
	if (isWatchWanted && !isWatchHeld) {
		setIsWatchHeld(true);
	}
	// The time counts only while the watch is connected, so a watch that
	// dropped reads what it missed before it closes.
	useEffect(() => {
		if (isWatchWanted || !isConnected) {
			return;
		}
		const timer = setTimeout(() => setIsWatchHeld(false), WATCH_LINGER_MS);
		return () => clearTimeout(timer);
	}, [isWatchWanted, isConnected]);

	// A watch goes on after the last event it handled, also when it opens
	// again, so calls of a background script in between are not lost. A
	// snapshot of older messages never moves the cursor.
	const cursorRef = useRef<number>(undefined);
	const firstCursor = snapshots.at(0)?.cursor;
	const isWatching = isWatchWanted || isWatchHeld;
	useEffect(() => {
		if (!isWatching || firstCursor === undefined) {
			return;
		}
		const closeWatch = createReconnectingWebSocket({
			connect() {
				const socket = watchChatNestedCalls(
					chatId,
					cursorRef.current ?? firstCursor,
				);
				socket.addEventListener("message", ({ parsedMessage, parseError }) => {
					if (parseError) {
						console.warn("Failed to parse nested call event:", parseError);
						return;
					}
					const { cursor, event, call } = parsedMessage;
					cursorRef.current = cursor;
					refreshAfterWorkspaceEvent(queryClient, chatId, event);
					if (call) {
						setWatchedCalls((calls) => foldNestedCalls(calls.values(), [call]));
					}
				});
				return socket;
			},
			onOpen: () => setIsConnected(true),
			onDisconnect: () => setIsConnected(false),
		});
		return () => {
			closeWatch();
			setIsConnected(false);
		};
	}, [chatId, firstCursor, isWatching, queryClient]);

	const [isWatchPaused, setIsWatchPaused] = useState(false);
	const isWatchDown = isWatching && firstCursor !== undefined && !isConnected;
	useEffect(() => {
		if (!isWatchDown) {
			return;
		}
		const timer = setTimeout(
			() => setIsWatchPaused(true),
			WATCH_PAUSED_NOTICE_MS,
		);
		return () => {
			clearTimeout(timer);
			setIsWatchPaused(false);
		};
	}, [isWatchDown]);

	return { nestedTools, isWatchPaused, ...readState, onRetry: retry };
};
