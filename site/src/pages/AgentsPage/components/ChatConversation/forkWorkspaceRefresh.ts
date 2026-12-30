import type { QueryClient } from "react-query";
import {
	invalidateChatEntity,
	invalidateChatsByWorkspace,
} from "#/api/queries/chats";
import { workspaceQuotaKey } from "#/api/queries/workspaceQuota";
import { invalidateWorkspaceListQueries } from "#/api/queries/workspaces";
import type { ForkCLIEvent, ForkCLIEventState } from "#/api/typesGenerated";

const WORKSPACE_TOOL_IDS: ReadonlySet<string> = new Set([
	"builtin:create_workspace",
	"builtin:start_workspace",
	"builtin:stop_workspace",
]);

/** The states after which the workspace may have changed. */
const FINISHED_STATES: ReadonlySet<ForkCLIEventState> = new Set([
	"completed",
	"canceled",
	"uncertain",
]);

/**
 * Refreshes the chat and the workspaces after a bash command changed one, as
 * useChatToolInvalidations does for a direct call. The stream shows only the
 * bash call, so this reads the events of its nested calls.
 */
export const refreshAfterWorkspaceEvent = (
	queryClient: QueryClient,
	chatId: string,
	{ tool_id, state }: Pick<ForkCLIEvent, "tool_id" | "state">,
): void => {
	if (!WORKSPACE_TOOL_IDS.has(tool_id) || !FINISHED_STATES.has(state)) {
		return;
	}
	void invalidateChatEntity(queryClient, chatId);
	void invalidateChatsByWorkspace(queryClient);
	void invalidateWorkspaceListQueries(queryClient);
	void queryClient.invalidateQueries({ queryKey: workspaceQuotaKey });
};
