import { isAxiosError } from "axios";
import { mutationOptions, type QueryClient, queryOptions } from "react-query";
import {
	getComputeInventory,
	probeComputeInstance,
	revokeComputeBinding,
} from "#/api/forkCompute";

/** Maximum workspace page size supported by the inventory API. */
export const computePageSize = 50;

const inventoryKey = (organizationId: string) => [
	"organization",
	organizationId,
	"compute",
];

/** Refresh server-assessed health as observations age. */
export const computeInventory = (organizationId: string, page = 1) =>
	queryOptions({
		queryKey: [...inventoryKey(organizationId), page],
		// Never redisplay an inactive page after another page was denied.
		gcTime: 0,
		queryFn: async ({ signal }) => {
			try {
				return await getComputeInventory(
					organizationId,
					(page - 1) * computePageSize,
					computePageSize,
					signal,
				);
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
				queryKey: inventoryKey(organizationId),
			}),
	});
