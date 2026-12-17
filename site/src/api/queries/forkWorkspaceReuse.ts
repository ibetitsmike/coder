import { mutationOptions, type QueryClient, queryOptions } from "react-query";
import {
	decideChatWorkspaceAttachment,
	getChatWorkspaceAttachments,
	getMyWorkspaceReuseConfirmation,
	getOrganizationWorkspaceReusePolicy,
	updateMyWorkspaceReusePreference,
	updateOrganizationWorkspaceReusePolicy,
} from "#/api/forkWorkspaceReuse";
import type {
	ForkDecideWorkspaceAttachmentRequest,
	ForkMemberWorkspaceReusePreference,
	ForkOrganizationWorkspaceReusePolicy,
} from "#/api/typesGenerated";
import { invalidateChatEntity } from "./chats";
import { forkPanelResyncInterval } from "./forkPanelResync";

/** Query key for the workspace attachment requests of a chat. */
export const chatWorkspaceAttachmentsKey = (chatId: string) =>
	["chats", "fork-workspace-attachments", chatId] as const;

/** Query options for the workspace attachment requests of a chat. */
export const chatWorkspaceAttachments = (chatId: string) =>
	queryOptions({
		queryKey: chatWorkspaceAttachmentsKey(chatId),
		queryFn: ({ signal }) => getChatWorkspaceAttachments(chatId, signal),
		refetchInterval: forkPanelResyncInterval,
	});

/**
 * Answers a pending attachment request, then reloads the requests and the
 * chat, whose workspace an approval sets.
 */
export const decideChatWorkspaceAttachmentMutation = (
	queryClient: QueryClient,
	chatId: string,
) =>
	mutationOptions({
		mutationFn: (req: ForkDecideWorkspaceAttachmentRequest) =>
			decideChatWorkspaceAttachment(chatId, req),
		onSettled: () => {
			void invalidateChatEntity(queryClient, chatId);
			void queryClient.invalidateQueries({
				queryKey: chatWorkspaceAttachmentsKey(chatId),
			});
		},
	});

const organizationWorkspaceReuseKey = (organizationId: string) =>
	["fork-workspace-reuse", "organizations", organizationId] as const;

/** Query key for the workspace reuse policy of an organization. */
export const organizationWorkspaceReusePolicyKey = (organizationId: string) =>
	[...organizationWorkspaceReuseKey(organizationId), "policy"] as const;

/** Query key for the current user's confirmation policy in an organization. */
export const myWorkspaceReuseConfirmationKey = (organizationId: string) =>
	[...organizationWorkspaceReuseKey(organizationId), "members", "me"] as const;

export const organizationWorkspaceReusePolicy = (organizationId: string) =>
	queryOptions({
		queryKey: organizationWorkspaceReusePolicyKey(organizationId),
		queryFn: ({ signal }) =>
			getOrganizationWorkspaceReusePolicy(organizationId, signal),
	});

/**
 * Sets the organization policy, then reloads everything of the organization,
 * because the mandate changes the policy in force for every member.
 */
export const updateOrganizationWorkspaceReusePolicyMutation = (
	queryClient: QueryClient,
	organizationId: string,
) =>
	mutationOptions({
		mutationFn: (req: ForkOrganizationWorkspaceReusePolicy) =>
			updateOrganizationWorkspaceReusePolicy(organizationId, req),
		onSuccess: (policy) => {
			queryClient.setQueryData(
				organizationWorkspaceReusePolicyKey(organizationId),
				policy,
			);
		},
		onSettled: () => {
			void queryClient.invalidateQueries({
				queryKey: organizationWorkspaceReuseKey(organizationId),
			});
		},
	});

export const myWorkspaceReuseConfirmation = (organizationId: string) =>
	queryOptions({
		queryKey: myWorkspaceReuseConfirmationKey(organizationId),
		queryFn: ({ signal }) =>
			getMyWorkspaceReuseConfirmation(organizationId, signal),
	});

export const updateMyWorkspaceReusePreferenceMutation = (
	queryClient: QueryClient,
	organizationId: string,
) =>
	mutationOptions({
		mutationFn: (req: ForkMemberWorkspaceReusePreference) =>
			updateMyWorkspaceReusePreference(organizationId, req),
		onSuccess: (confirmation) => {
			queryClient.setQueryData(
				myWorkspaceReuseConfirmationKey(organizationId),
				confirmation,
			);
		},
		onSettled: () => {
			void queryClient.invalidateQueries({
				queryKey: myWorkspaceReuseConfirmationKey(organizationId),
			});
		},
	});
