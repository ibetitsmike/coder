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

export const chatWorkspaceReusePolicyKey = [
	"chats",
	"fork-workspace-reuse",
	"policy",
] as const;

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

// The server returns no body, so the request is the confirmed value. It stays
// when a later refetch fails.
const storeConfirmed = async <T>(
	queryClient: QueryClient,
	queryKey: QueryKey,
	confirmed: T,
) => {
	// A refetch that started before the save would overwrite it.
	await queryClient.cancelQueries({ queryKey });
	queryClient.setQueryData<T>(queryKey, confirmed);
};

export const updateChatWorkspaceReusePolicy = (queryClient: QueryClient) =>
	mutationOptions({
		mutationFn: putPolicy,
		onSuccess: (_, req: ChatWorkspaceReusePolicy) =>
			storeConfirmed(queryClient, chatWorkspaceReusePolicyKey, req),
	});

export const updateChatWorkspaceReuseSettings = (queryClient: QueryClient) =>
	mutationOptions({
		mutationFn: putSettings,
		onSuccess: (_, req: ChatWorkspaceReuseSettings) =>
			storeConfirmed(queryClient, chatWorkspaceReuseSettingsKey, req),
	});
