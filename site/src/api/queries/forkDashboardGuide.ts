import { mutationOptions } from "react-query";
import { forkDashboardGuideApi } from "#/api/forkDashboardGuide";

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
