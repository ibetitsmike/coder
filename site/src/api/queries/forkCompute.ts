import { isAxiosError } from "axios";
import { mutationOptions, type QueryClient, queryOptions } from "react-query";
import {
	approveComputeProfile,
	connectComputeInstance,
	createComputeBinding,
	disconnectComputeInstance,
	getComputeInventory,
	probeComputeInstance,
	revokeComputeBinding,
} from "#/api/forkCompute";
import type {
	ForkComputeBindingRequest,
	ForkComputeInstanceRequest,
	ForkComputeProfileRequest,
} from "#/api/typesGenerated";

const computeKey = (organizationId: string) =>
	["organization", organizationId, "compute"] as const;

export const computeInventoryKey = (organizationId: string, page = 1) =>
	[...computeKey(organizationId), page] as const;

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

type ComputeAction =
	| { action: "probe"; instanceId: string }
	| { action: "disconnect"; instanceId: string }
	| { action: "revoke"; bindingId: string }
	| { action: "approve"; profile: ForkComputeProfileRequest }
	| { action: "connect"; instance: ForkComputeInstanceRequest }
	| { action: "grant"; binding: ForkComputeBindingRequest };

const runComputeAction = (organizationId: string, request: ComputeAction) => {
	switch (request.action) {
		case "probe":
			return probeComputeInstance(organizationId, request.instanceId);
		case "disconnect":
			return disconnectComputeInstance(organizationId, request.instanceId);
		case "revoke":
			return revokeComputeBinding(organizationId, request.bindingId);
		case "approve":
			return approveComputeProfile(organizationId, request.profile);
		case "connect":
			return connectComputeInstance(organizationId, request.instance);
		case "grant":
			return createComputeBinding(organizationId, request.binding);
	}
};

/** A conflict means inventory may be stale. */
export const updateComputeInventory = (
	client: QueryClient,
	organizationId: string,
) =>
	mutationOptions({
		mutationFn: (request: ComputeAction) =>
			runComputeAction(organizationId, request),
		onSettled: async () => {
			// Every page carries the approved profiles, so refresh the open one.
			const pages = { queryKey: computeKey(organizationId) };
			// Invalidation can reuse an in-flight initial load and miss the mutation.
			await client.cancelQueries(pages);
			await client.invalidateQueries(pages);
		},
	});
