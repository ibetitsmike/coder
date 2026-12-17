// This file is fork code: the fork-workspace-reuse experiment's API calls
// live here so api.ts, an upstream file, stays unchanged.

import { API } from "./api";
import type {
	ForkChatWorkspaceAttachmentRequest,
	ForkDecideWorkspaceAttachmentRequest,
	ForkMemberWorkspaceReuseConfirmation,
	ForkMemberWorkspaceReusePreference,
	ForkOrganizationWorkspaceReusePolicy,
} from "./typesGenerated";

const organizationPolicyPath = (organizationId: string) =>
	`/api/v2/chats/fork/organizations/${organizationId}/workspace-reuse-policy`;

const memberPreferencePath = (organizationId: string) =>
	`/api/v2/chats/fork/organizations/${organizationId}/members/me/workspace-reuse`;

/** Fetches whether the organization requires confirmation for every member. */
export const getOrganizationWorkspaceReusePolicy = async (
	organizationId: string,
	signal?: AbortSignal,
): Promise<ForkOrganizationWorkspaceReusePolicy> => {
	const response =
		await API.getAxiosInstance().get<ForkOrganizationWorkspaceReusePolicy>(
			organizationPolicyPath(organizationId),
			{ signal },
		);
	return response.data;
};

/** Sets whether the organization requires confirmation for every member. */
export const updateOrganizationWorkspaceReusePolicy = async (
	organizationId: string,
	req: ForkOrganizationWorkspaceReusePolicy,
): Promise<ForkOrganizationWorkspaceReusePolicy> => {
	const response =
		await API.getAxiosInstance().put<ForkOrganizationWorkspaceReusePolicy>(
			organizationPolicyPath(organizationId),
			req,
		);
	return response.data;
};

/** Fetches the confirmation policy that applies to the current user. */
export const getMyWorkspaceReuseConfirmation = async (
	organizationId: string,
	signal?: AbortSignal,
): Promise<ForkMemberWorkspaceReuseConfirmation> => {
	const response =
		await API.getAxiosInstance().get<ForkMemberWorkspaceReuseConfirmation>(
			memberPreferencePath(organizationId),
			{ signal },
		);
	return response.data;
};

/**
 * Sets the current user's preference and returns the policy in force, which
 * the organization's mandate can override.
 */
export const updateMyWorkspaceReusePreference = async (
	organizationId: string,
	req: ForkMemberWorkspaceReusePreference,
): Promise<ForkMemberWorkspaceReuseConfirmation> => {
	const response =
		await API.getAxiosInstance().put<ForkMemberWorkspaceReuseConfirmation>(
			memberPreferencePath(organizationId),
			req,
		);
	return response.data;
};

/** Fetches the requests of a chat to attach an existing workspace. */
export const getChatWorkspaceAttachments = async (
	chatId: string,
	signal?: AbortSignal,
): Promise<ForkChatWorkspaceAttachmentRequest[]> => {
	const response = await API.getAxiosInstance().get<
		ForkChatWorkspaceAttachmentRequest[]
	>(`/api/v2/chats/fork/${chatId}/workspace-attachments`, { signal });
	return response.data;
};

/**
 * Approves or declines a pending attachment request. The server checks the
 * workspace again before it attaches it.
 */
export const decideChatWorkspaceAttachment = async (
	chatId: string,
	req: ForkDecideWorkspaceAttachmentRequest,
): Promise<ForkChatWorkspaceAttachmentRequest> => {
	const response =
		await API.getAxiosInstance().post<ForkChatWorkspaceAttachmentRequest>(
			`/api/v2/chats/fork/${chatId}/workspace-attachments`,
			req,
		);
	return response.data;
};
