import { isAxiosError } from "axios";
import { useMutation, useQuery, useQueryClient } from "react-query";
import { getErrorMessage } from "#/api/errors";
import {
	computeInventory,
	updateComputeInventory,
} from "#/api/queries/forkCompute";
import { EmptyState } from "#/components/EmptyState/EmptyState";
import { toast } from "#/components/Toaster/toast";
import { useDashboard } from "#/modules/dashboard/useDashboard";
import { useOrganizationSettings } from "#/modules/management/OrganizationSettingsLayout";
import NotFoundPage from "#/pages/NotFoundPage/NotFoundPage";
import { pageTitle } from "#/utils/page";
import { ForkComputeView } from "./ForkComputeView";

/** Loads the organization inventory only when the fork-compute experiment is enabled. */
const ForkComputePage: React.FC = () => {
	const { organization } = useOrganizationSettings();
	const { experiments } = useDashboard();
	if (!experiments.includes("fork-compute")) {
		return <NotFoundPage />;
	}
	if (!organization) {
		return <EmptyState message="Organization not found" />;
	}
	return (
		<>
			<title>
				{pageTitle("Compute", organization.display_name || organization.name)}
			</title>
			<Inventory key={organization.id} organizationId={organization.id} />
		</>
	);
};

type InventoryProps = { organizationId: string };

const mutationError = (error: unknown, fallback: string) =>
	isAxiosError(error) && error.response?.status === 409
		? "The compute catalog changed. Review the inventory and retry."
		: getErrorMessage(error, fallback);

const Inventory: React.FC<InventoryProps> = ({ organizationId }) => {
	const queryClient = useQueryClient();
	const { data, error } = useQuery(computeInventory(organizationId));
	const denied = data && "denied" in data;
	const update = useMutation(
		updateComputeInventory(queryClient, organizationId),
	);
	return (
		<ForkComputeView
			inventory={denied ? undefined : data}
			error={denied ? data.denied : error}
			pending={update.isPending}
			onProbe={(instanceId) =>
				update.mutate(
					{ instanceId },
					{
						onSuccess: () => toast.success("Probe complete."),
						onError: (error) =>
							toast.error(mutationError(error, "Probe failed.")),
					},
				)
			}
			onRevoke={(bindingId) =>
				update.mutate(
					{ bindingId },
					{
						onSuccess: () => toast.success("Binding revoked."),
						onError: (error) =>
							toast.error(mutationError(error, "Failed to revoke binding.")),
					},
				)
			}
		/>
	);
};

export default ForkComputePage;
