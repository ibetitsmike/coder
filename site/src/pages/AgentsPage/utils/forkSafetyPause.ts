// This file is fork code: it finds the chats that the runaway guard paused.

import type { Chat, ChatQueuedMessage, ChatStatus } from "#/api/typesGenerated";
import type { LiveStatusModel } from "../components/ChatConversation/liveStatusModel";

/** Reports whether the runaway guard paused the chat, as the server decides it. */
export const isSafetyPaused = (
	chat: Pick<Chat, "status" | "last_error">,
): boolean =>
	chat.status === "error" && chat.last_error?.kind === "safety_pause";

/**
 * Returns the pause that the page shows, or undefined. It is liveStatus itself,
 * or lastError when liveStatus is the error of a failed send: the chat is still
 * paused then.
 */
export const getSafetyPause = (
	liveStatus: LiveStatusModel,
	chatStatus: ChatStatus | null,
	lastError: Chat["last_error"],
): { message: string; detail?: string } | undefined => {
	if (liveStatus.phase !== "failed" || !chatStatus) {
		return undefined;
	}
	if (liveStatus.kind === "safety_pause") {
		return liveStatus;
	}
	return isSafetyPaused({ status: chatStatus, last_error: lastError })
		? lastError
		: undefined;
};

/** Who can continue a paused chat. */
export type SafetyPauseContinuer = "viewer" | "owner" | "nobody";

/** Returns who can continue the chat. Nobody can message a workflow step. */
export const getSafetyPauseContinuer = (
	chat: Pick<Chat, "parent_chat_id"> &
		Partial<Pick<Chat, "archived" | "labels">>,
	isReadOnly: boolean,
): SafetyPauseContinuer => {
	const isWorkflowStep = chat.parent_chat_id && chat.labels?.coder_workflow_run;
	if (chat.archived || isWorkflowStep) {
		return "nobody";
	}
	return isReadOnly ? "owner" : "viewer";
};

/** Reports whether messages wait that the next message of the user releases. */
export const hasWaitingSteerMessages = (
	queuedMessages: readonly Pick<ChatQueuedMessage, "busy_behavior">[],
): boolean =>
	queuedMessages.some(({ busy_behavior }) => busy_behavior === "steer");

/** Returns the paused chats that somebody can still continue. */
export const getSafetyPausedChats = (chats: readonly Chat[]): Chat[] =>
	chats.filter(
		(chat) =>
			isSafetyPaused(chat) && getSafetyPauseContinuer(chat, false) !== "nobody",
	);
