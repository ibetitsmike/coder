import { mutationOptions } from "react-query";
import { forkDashboardGuideApi } from "#/api/forkDashboardGuide";

/**
 * The question is read-only on the server, so the mutation invalidates no
 * query cache.
 */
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
