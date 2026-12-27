// This file is fork code: it finds the chats that the runaway guard paused.

import type { Chat, ChatStatus } from "#/api/typesGenerated";
import type { LiveStatusModel } from "../components/ChatConversation/liveStatusModel";

/** Reports whether the runaway guard paused the chat, as the server decides it. */
export const isSafetyPaused = (
	chat: Pick<Chat, "status" | "last_error">,
): boolean =>
	chat.status === "error" && chat.last_error?.kind === "safety_pause";

/** Reports whether the live status of a chat is a safety pause. */
export const isSafetyPauseStatus = (
	liveStatus: LiveStatusModel,
): liveStatus is Extract<LiveStatusModel, { phase: "failed" }> =>
	liveStatus.phase === "failed" && liveStatus.kind === "safety_pause";

/**
 * Returns the text of the pause that the page shows, or undefined. A failed
 * send shows its own error, and the chat below it is still paused.
 */
export const getSafetyPause = (
	liveStatus: LiveStatusModel,
	chatStatus: ChatStatus | null,
	lastError: Chat["last_error"],
): { message: string; detail?: string } | undefined => {
	if (isSafetyPauseStatus(liveStatus)) {
		return liveStatus;
	}
	return liveStatus.phase === "failed" &&
		chatStatus &&
		isSafetyPaused({ status: chatStatus, last_error: lastError })
		? lastError
		: undefined;
};

/** Returns the paused chats that somebody can still continue. */
export const getSafetyPausedChats = (chats: readonly Chat[]): Chat[] =>
	chats.filter((chat) => !chat.archived && isSafetyPaused(chat));
