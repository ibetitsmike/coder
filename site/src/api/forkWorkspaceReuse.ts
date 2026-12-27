// This file is fork code: the settings of the fork-workspace-reuse experiment
// live here so api.ts, an upstream file, stays unchanged.

import { API } from "./api";
import type {
	ChatWorkspaceReusePolicy,
	ChatWorkspaceReuseSettings,
} from "./typesGenerated";

const policyPath = "/api/v2/chats/fork/config/workspace-reuse";
const settingsPath = "/api/v2/chats/fork/config/user-workspace-reuse";

/** Reads the setting of the deployment, which every signed-in user can read. */
export const getChatWorkspaceReusePolicy = async (
	signal?: AbortSignal,
): Promise<ChatWorkspaceReusePolicy> => {
	const response = await API.getAxiosInstance().get<ChatWorkspaceReusePolicy>(
		policyPath,
		{ signal },
	);
	return response.data;
};

/**
 * Replaces the setting of the deployment. It needs permission to change the
 * deployment settings, and the server returns no body.
 */
export const updateChatWorkspaceReusePolicy = async (
	req: ChatWorkspaceReusePolicy,
): Promise<void> => {
	await API.getAxiosInstance().put(policyPath, req);
};

/** Reads the choice of the signed-in user. */
export const getChatWorkspaceReuseSettings = async (
	signal?: AbortSignal,
): Promise<ChatWorkspaceReuseSettings> => {
	const response = await API.getAxiosInstance().get<ChatWorkspaceReuseSettings>(
		settingsPath,
		{ signal },
	);
	return response.data;
};

/**
 * Replaces the choice of the signed-in user. The server returns no body.
 */
export const updateChatWorkspaceReuseSettings = async (
	req: ChatWorkspaceReuseSettings,
): Promise<void> => {
	await API.getAxiosInstance().put(settingsPath, req);
};
