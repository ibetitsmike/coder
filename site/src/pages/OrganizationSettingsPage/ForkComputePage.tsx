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

const Inventory: React.FC<InventoryProps> = ({ organizationId }) => {
	const queryClient = useQueryClient();
	const inventory = useQuery(computeInventory(organizationId));
	const status = isAxiosError(inventory.error)
		? inventory.error.response?.status
		: undefined;
	const denied = status === 401 || status === 403 || status === 404;
	const update = useMutation(
		updateComputeInventory(queryClient, organizationId),
	);
	return (
		<ForkComputeView
			inventory={denied ? undefined : inventory.data}
			error={inventory.error}
			pending={update.isPending}
			onProbe={(instanceId) =>
				update.mutate(
					{ instanceId },
					{
						onSuccess: () => toast.success("Probe complete."),
						onError: (error) =>
							toast.error(getErrorMessage(error, "Probe failed.")),
					},
				)
			}
			onRevoke={(bindingId) =>
				update.mutate(
					{ bindingId },
					{
						onSuccess: () => toast.success("Binding revoked."),
						onError: (error) =>
							toast.error(getErrorMessage(error, "Failed to revoke binding.")),
					},
				)
			}
		/>
	);
};

export default ForkComputePage;
