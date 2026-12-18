import { isAxiosError } from "axios";
import { mutationOptions, type QueryClient, queryOptions } from "react-query";
import {
	getComputeInventory,
	probeComputeInstance,
	revokeComputeBinding,
} from "#/api/forkCompute";

/** Only the first page can contain instances with adapter actions. */
export const computeInventoryKey = (organizationId: string, page = 1) =>
	["organization", organizationId, "compute", page] as const;

/** Refresh server-assessed health as observations age. */
export const computeInventory = (organizationId: string, page: number) =>
	queryOptions({
		queryKey: computeInventoryKey(organizationId, page),
		// Discard inactive pages because a denial replaces only the requested page.
		gcTime: 0,
		queryFn: async ({ signal }) => {
			try {
				return await getComputeInventory(organizationId, page, signal);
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

/** A conflict means inventory may be stale. */
export const updateComputeInventory = (
	client: QueryClient,
	organizationId: string,
) =>
	mutationOptions({
		mutationFn: (action: { instanceId: string } | { bindingId: string }) =>
			"instanceId" in action
				? probeComputeInstance(organizationId, action.instanceId)
				: revokeComputeBinding(organizationId, action.bindingId),
		onSettled: async () => {
			const firstPage = {
				queryKey: computeInventoryKey(organizationId),
				exact: true,
			};
			// Invalidation can reuse an in-flight initial load and miss the mutation.
			await client.cancelQueries(firstPage);
			await client.invalidateQueries(firstPage);
		},
	});
