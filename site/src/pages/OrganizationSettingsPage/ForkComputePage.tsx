import { isAxiosError } from "axios";
import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import { getErrorMessage } from "#/api/errors";
import {
	computeInventory,
	computePageSize,
	updateComputeInventory,
} from "#/api/queries/forkCompute";
import { EmptyState } from "#/components/EmptyState/EmptyState";
import { PaginationWidgetBase } from "#/components/PaginationWidget/PaginationWidgetBase";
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
	const [page, setPage] = useState(1);
	const { data, error } = useQuery(computeInventory(organizationId, page));
	const denied = data && "denied" in data;
	const inventory = denied ? undefined : data;
	const count = inventory?.workspace_count ?? 0;
	const update = useMutation(
		updateComputeInventory(queryClient, organizationId),
	);
	return (
		<>
			<ForkComputeView
				inventory={inventory}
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
			{!denied && (
				<PaginationWidgetBase
					currentPage={page}
					pageSize={computePageSize}
					totalRecords={count}
					totalPages={Math.max(page, Math.ceil(count / computePageSize))}
					onPageChange={setPage}
				/>
			)}
		</>
	);
};

export default ForkComputePage;
