import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import {
	computeInventory,
	updateComputeInventory,
} from "#/api/queries/forkCompute";
import { organizationMembers } from "#/api/queries/organizations";
import { EmptyState } from "#/components/EmptyState/EmptyState";
import { toast } from "#/components/Toaster/toast";
import { useDashboard } from "#/modules/dashboard/useDashboard";
import { useOrganizationSettings } from "#/modules/management/OrganizationSettingsLayout";
import NotFoundPage from "#/pages/NotFoundPage/NotFoundPage";
import { pageTitle } from "#/utils/page";
import { computeErrorMessage } from "./ForkComputeFormDialog";
import { ForkComputeView } from "./ForkComputeView";

/** Disabled deployments return a not-found page without requesting the inventory. */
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
	const [page, setPage] = useState(1);
	const { data, error } = useQuery(computeInventory(organizationId, page));
	const denied = data && "denied" in data;
	const inventory = denied ? undefined : data;
	const members = useQuery({
		...organizationMembers(organizationId, { limit: 0 }),
		enabled: inventory?.can_manage ?? false,
	});
	const update = useMutation(
		updateComputeInventory(queryClient, organizationId),
	);
	return (
		<ForkComputeView
			organizationId={organizationId}
			inventory={inventory}
			members={members.data?.members}
			membersError={members.error}
			onRetryMembers={() => void members.refetch()}
			error={error ?? (denied ? data.denied : null)}
			page={page}
			onPageChange={setPage}
			pending={update.isPending}
			onProbe={(instanceId) =>
				update.mutate(
					{ action: "probe", instanceId },
					{
						onSuccess: () => toast.success("Probe complete."),
						onError: (error) =>
							toast.error(computeErrorMessage(error, "Probe failed.")),
					},
				)
			}
			onRevoke={(bindingId) =>
				update.mutate(
					{ action: "revoke", bindingId },
					{
						onSuccess: () => toast.success("Access revoked."),
						onError: (error) =>
							toast.error(
								computeErrorMessage(error, "Failed to revoke access."),
							),
					},
				)
			}
			onDisconnect={(instanceId) =>
				update.mutate(
					{ action: "disconnect", instanceId },
					{
						onSuccess: () => toast.success("Resource disconnected."),
						onError: (error) =>
							toast.error(
								computeErrorMessage(error, "Failed to disconnect resource."),
							),
					},
				)
			}
		/>
	);
};

export default ForkComputePage;
