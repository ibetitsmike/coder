import { isAxiosError } from "axios";
import { mutationOptions, type QueryClient, queryOptions } from "react-query";
import {
	getComputeInventory,
	probeComputeInstance,
	revokeComputeBinding,
} from "#/api/forkCompute";

/** Refresh server-assessed health as observations age. */
export const computeInventory = (organizationId: string) =>
	queryOptions({
		queryKey: ["organization", organizationId, "compute"],
		queryFn: async ({ signal }) => {
			try {
				return await getComputeInventory(organizationId, signal);
			} catch (error) {
				const status = isAxiosError(error) ? error.response?.status : undefined;
				if (status === 401 || status === 403 || status === 404) {
					// A thrown refetch error would leave previously authorized data cached.
					return { denied: error };
				}
				throw error;
			}
		},
		refetchInterval: 60_000,
	});

/** Even an unsuccessful probe can update health. */
export const updateComputeInventory = (
	client: QueryClient,
	organizationId: string,
) =>
	mutationOptions({
		mutationFn: (action: { instanceId: string } | { bindingId: string }) =>
			"instanceId" in action
				? probeComputeInstance(organizationId, action.instanceId)
				: revokeComputeBinding(organizationId, action.bindingId),
		onSettled: () =>
			client.invalidateQueries({
				queryKey: computeInventory(organizationId).queryKey,
			}),
	});
