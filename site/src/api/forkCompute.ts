import { API } from "./api";

import type { ForkComputeInventory } from "./typesGenerated";

const computePath = (organizationId: string) =>
	`/api/v2/organizations/${organizationId}/compute`;

/** Loads the instances visible to the current viewer. */
export const getComputeInventory = async (
	organizationId: string,
	offset: number,
	limit: number,
	signal: AbortSignal,
) => {
	const response = await API.getAxiosInstance().get<ForkComputeInventory>(
		computePath(organizationId),
		{ signal, params: { offset, limit } },
	);
	return response.data;
};

/** Requests a fresh observation from the instance's adapter. */
export const probeComputeInstance = async (
	organizationId: string,
	instanceId: string,
) => {
	await API.getAxiosInstance().post(
		`${computePath(organizationId)}/probes/${instanceId}`,
	);
};

/** Revokes a single operation grant without disconnecting the instance. */
export const revokeComputeBinding = async (
	organizationId: string,
	bindingId: string,
) => {
	await API.getAxiosInstance().delete(
		`${computePath(organizationId)}/bindings/${bindingId}`,
	);
};
