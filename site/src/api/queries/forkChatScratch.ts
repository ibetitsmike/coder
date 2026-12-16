import { queryOptions } from "react-query";
import { getForkWorkspaceActiveChats } from "#/api/forkChatScratch";

/**
 * Caches one answer per workspace and excluded chat. A new chat has no chat to
 * exclude and uses null, so its answer is never shared with an existing chat
 * that asks about the same workspace.
 */
export const forkWorkspaceActiveChatsKey = (
	workspaceId: string,
	excludeChatId: string | undefined,
) =>
	[
		"chats",
		"fork-workspace-active-chats",
		workspaceId,
		excludeChatId ?? null,
	] as const;

/** Query options for whether other chats are active on a workspace. */
export const forkWorkspaceActiveChats = (
	workspaceId: string,
	excludeChatId: string | undefined,
) =>
	queryOptions({
		queryKey: forkWorkspaceActiveChatsKey(workspaceId, excludeChatId),
		queryFn: ({ signal }) =>
			getForkWorkspaceActiveChats(workspaceId, excludeChatId, signal),
		// Chat activity changes often, so each attach reads it fresh.
		staleTime: 0,
	});
