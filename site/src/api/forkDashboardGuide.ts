// This file is fork code: the fork-dashboard-guide experiment's API calls
// live here so api.ts, an upstream file, stays unchanged.

import { API } from "./api";
import type {
	ForkDashboardGuideAskRequest,
	ForkDashboardGuideAskResponse,
	ForkDashboardGuideConfirmRequest,
} from "./typesGenerated";

/**
 * The dashboard guide API. It is an object, so stories can replace a call
 * with spyOn.
 */
export const forkDashboardGuideApi = {
	/**
	 * Asks the organization's chat model a how-to question about the
	 * dashboard. The server creates no chat and binds no workspace.
	 */
	ask: async (
		organizationId: string,
		request: ForkDashboardGuideAskRequest,
	): Promise<ForkDashboardGuideAskResponse> => {
		const response =
			await API.getAxiosInstance().post<ForkDashboardGuideAskResponse>(
				`/api/v2/chats/fork/organizations/${organizationId}/dashboard-guide/ask`,
				request,
			);
		return response.data;
	},
	/**
	 * Checks the user's current permission for one confirmed guide action and
	 * audits the confirmation. It takes no action.
	 */
	confirm: async (
		organizationId: string,
		request: ForkDashboardGuideConfirmRequest,
	): Promise<void> => {
		await API.getAxiosInstance().post(
			`/api/v2/chats/fork/organizations/${organizationId}/dashboard-guide/confirm`,
			request,
		);
	},
};
