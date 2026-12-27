import {
	mutationOptions,
	type QueryClient,
	type QueryKey,
	queryOptions,
} from "react-query";
import {
	getChatWorkspaceReusePolicy,
	getChatWorkspaceReuseSettings,
	updateChatWorkspaceReusePolicy as putPolicy,
	updateChatWorkspaceReuseSettings as putSettings,
} from "#/api/forkWorkspaceReuse";
import type {
	ChatWorkspaceReusePolicy,
	ChatWorkspaceReuseSettings,
} from "#/api/typesGenerated";

/** Query key for the setting of the deployment. */
export const chatWorkspaceReusePolicyKey = [
	"chats",
	"fork-workspace-reuse",
	"policy",
] as const;

/** Query key for the choice of the signed-in user. */
export const chatWorkspaceReuseSettingsKey = [
	"chats",
	"fork-workspace-reuse",
	"user",
] as const;

/** The setting of the deployment. The switch of the user shows it too. */
export const chatWorkspaceReusePolicy = () =>
	queryOptions({
		queryKey: chatWorkspaceReusePolicyKey,
		queryFn: ({ signal }) => getChatWorkspaceReusePolicy(signal),
	});

/** The choice of the signed-in user. */
export const chatWorkspaceReuseSettings = () =>
	queryOptions({
		queryKey: chatWorkspaceReuseSettingsKey,
		queryFn: ({ signal }) => getChatWorkspaceReuseSettings(signal),
	});

// The confirmed value stays when a later refetch fails.
const storeConfirmed = async <T>(
	queryClient: QueryClient,
	queryKey: QueryKey,
	confirmed: T,
) => {
	// A refetch that started before the save would overwrite it.
	await queryClient.cancelQueries({ queryKey });
	queryClient.setQueryData<T>(queryKey, confirmed);
};

/**
 * Replaces the setting of the deployment. The server returns no body, so the
 * cache takes the value that was sent once the server confirms it.
 */
export const updateChatWorkspaceReusePolicy = (queryClient: QueryClient) =>
	mutationOptions({
		mutationFn: putPolicy,
		onSuccess: (_, req: ChatWorkspaceReusePolicy) =>
			storeConfirmed(queryClient, chatWorkspaceReusePolicyKey, req),
	});

/**
 * Replaces the choice of the signed-in user. The server returns no body, so the
 * cache takes the value that was sent once the server confirms it.
 */
export const updateChatWorkspaceReuseSettings = (queryClient: QueryClient) =>
	mutationOptions({
		mutationFn: putSettings,
		onSuccess: (_, req: ChatWorkspaceReuseSettings) =>
			storeConfirmed(queryClient, chatWorkspaceReuseSettingsKey, req),
	});
