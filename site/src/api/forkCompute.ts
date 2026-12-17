import { API } from "./api";

/** Inventory returned by the organization compute routes, outside codersdk. */
export type ForkComputeInventory = {
	readonly can_manage: boolean;
	readonly instances: readonly ForkComputeInstance[];
};

/** Common inventory fields across adapter types and workspace projections. */
export type ForkComputeInstance = {
	readonly id: string;
	readonly name: string;
	readonly type: string;
	readonly profile: string;
	readonly version: number;
	readonly operator: string;
	readonly limits: string;
	readonly owner: string;
	readonly management: string;
	readonly lifetime: string;
	readonly health: string;
	readonly observed_at?: string;
	readonly usage?: number;
	readonly cost?: number;
	readonly operations: readonly string[];
	readonly bindings: readonly {
		readonly id: string;
		readonly instance_id: string;
		readonly consumer: string;
		readonly operation: string;
		readonly scope: string;
		readonly expires_at: string;
	}[];
};

const computePath = (organizationId: string) =>
	`/api/v2/organizations/${organizationId}/compute`;

/** Loads the instances visible to the current viewer. */
export const getComputeInventory = async (
	organizationId: string,
	signal: AbortSignal,
) => {
	const response = await API.getAxiosInstance().get<ForkComputeInventory>(
		computePath(organizationId),
		{ signal },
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
