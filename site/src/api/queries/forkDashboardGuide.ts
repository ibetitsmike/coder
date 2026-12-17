import { mutationOptions } from "react-query";
import { forkDashboardGuideApi } from "#/api/forkDashboardGuide";
import type { ForkDashboardGuideConfirmRequest } from "#/api/typesGenerated";

/** Asks the dashboard guide of an organization one how-to question. */
export const askForkDashboardGuideMutation = () =>
	mutationOptions({
		mutationFn: ({
			organizationId,
			question,
		}: {
			organizationId: string;
			question: string;
		}) => forkDashboardGuideApi.ask(organizationId, { question }),
	});

/**
 * Confirms the exact target of a guide action in an organization. The
 * dashboard takes the action only after this succeeds.
 */
export const confirmForkDashboardGuideMutation = () => ({
	mutationFn: ({
		organizationId,
		request,
	}: {
		organizationId: string;
		request: ForkDashboardGuideConfirmRequest;
	}) => forkDashboardGuideApi.confirm(organizationId, request),
});
