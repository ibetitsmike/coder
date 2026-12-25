import { getOffset } from "#/components/PaginationWidget/utils";
import { API } from "./api";
import type {
	ForkComputeBindingRequest,
	ForkComputeInstanceRequest,
	ForkComputeInventory,
	ForkComputeProfileRequest,
} from "./typesGenerated";

/** The workspace limit excludes external instances on the first page. */
export const computePageSize = 50;

const computePath = (organizationId: string) =>
	`/api/v2/organizations/${organizationId}/compute`;

/** Inventory pages start at 1. */
export const getComputeInventory = async (
	organizationId: string,
	page: number,
	signal: AbortSignal,
) => {
	const response = await API.getAxiosInstance().get<ForkComputeInventory>(
		computePath(organizationId),
		{
			signal,
			params: {
				offset: getOffset(page, computePageSize),
				limit: computePageSize,
			},
		},
	);
	return response.data;
};

/** A successful probe request can record degraded health. */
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

/** Approves an immutable profile version without changing any instance. */
export const approveComputeProfile = async (
	organizationId: string,
	req: ForkComputeProfileRequest,
) => {
	await API.getAxiosInstance().post(
		`${computePath(organizationId)}/profiles`,
		req,
	);
};

/** A request with an ID reconnects that disconnected instance. */
export const connectComputeInstance = async (
	organizationId: string,
	req: ForkComputeInstanceRequest,
) => {
	await API.getAxiosInstance().post(
		`${computePath(organizationId)}/instances`,
		req,
	);
};

/** Revokes every binding and keeps the external service and its data. */
export const disconnectComputeInstance = async (
	organizationId: string,
	instanceId: string,
) => {
	await API.getAxiosInstance().delete(
		`${computePath(organizationId)}/instances/${instanceId}`,
	);
};

/** Grants one operation on an instance to an organization member. */
export const createComputeBinding = async (
	organizationId: string,
	req: ForkComputeBindingRequest,
) => {
	await API.getAxiosInstance().post(
		`${computePath(organizationId)}/bindings`,
		req,
	);
};
