import { queryOptions } from "react-query";
import { getForkWorkspaceActiveChats } from "#/api/forkChatScratch";

/** Query key for whether other chats are active on a workspace. */
const forkWorkspaceActiveChatsKey = (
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
