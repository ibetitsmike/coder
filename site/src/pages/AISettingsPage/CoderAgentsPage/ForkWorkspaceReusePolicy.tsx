// This file is fork code: the fork-workspace-reuse experiment's organization
// policy section, rendered after the upstream organization agent settings.

import { useContext, useId } from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import { getErrorDetail, getErrorMessage } from "#/api/errors";
import {
	organizationWorkspaceReusePolicy,
	updateOrganizationWorkspaceReusePolicyMutation,
} from "#/api/queries/forkWorkspaceReuse";
import type { Organization } from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { RetryButton } from "#/components/RetryButton/RetryButton";
import { Skeleton } from "#/components/Skeleton/Skeleton";
import { Switch } from "#/components/Switch/Switch";
import { toast } from "#/components/Toaster/toast";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { SectionHeader } from "#/pages/AgentsPage/components/SectionHeader";

type ForkWorkspaceReusePolicyProps = {
	organization: Organization;
	canEdit: boolean;
};

const description =
	"Every member confirms each request of a chat to attach one of their existing workspaces. Members can't turn confirmation off while this is on.";

/**
 * Renders the organization's workspace reuse policy when fork-workspace-reuse
 * is on. Any member can read the policy; only editors can change it.
 */
export const ForkWorkspaceReusePolicy: React.FC<
	ForkWorkspaceReusePolicyProps
> = ({ organization, canEdit }) => {
	// Upstream stories and tests mount OrganizationAgentSettings without a
	// DashboardProvider, so a missing dashboard counts as the experiment off.
	const isExperimentEnabled =
		useContext(DashboardContext)?.experiments.includes(
			"fork-workspace-reuse",
		) ?? false;
	if (!isExperimentEnabled) {
		return null;
	}
	return (
		<ForkWorkspaceReusePolicySection
			organizationId={organization.id}
			canEdit={canEdit}
		/>
	);
};

const ForkWorkspaceReusePolicySection: React.FC<{
	organizationId: string;
	canEdit: boolean;
}> = ({ organizationId, canEdit }) => {
	const labelId = useId();
	const descriptionId = useId();
	const queryClient = useQueryClient();
	const policyQuery = useQuery(
		organizationWorkspaceReusePolicy(organizationId),
	);
	const updateMutation = useMutation({
		...updateOrganizationWorkspaceReusePolicyMutation(
			queryClient,
			organizationId,
		),
		onError: (error) => {
			toast.error(
				getErrorMessage(error, "Failed to update the workspace reuse policy."),
				{ description: getErrorDetail(error) },
			);
		},
	});

	let action: React.ReactNode = null;
	if (policyQuery.isPending) {
		action = <Skeleton className="h-5 w-9" />;
	} else if (policyQuery.data) {
		action = (
			<Switch
				aria-labelledby={labelId}
				aria-describedby={descriptionId}
				checked={
					updateMutation.isPending
						? updateMutation.variables.require_confirmation
						: policyQuery.data.require_confirmation
				}
				disabled={!canEdit || updateMutation.isPending}
				onCheckedChange={(checked) =>
					updateMutation.mutate({ require_confirmation: checked })
				}
			/>
		);
	}

	return (
		<div className="flex flex-col gap-4 rounded-lg border border-solid border-border px-6 py-7">
			<SectionHeader
				level="section"
				label={
					<span id={labelId}>Require confirmation to reuse workspaces</span>
				}
				description={
					canEdit
						? description
						: `${description} You don't have permission to change this setting.`
				}
				descriptionId={descriptionId}
				action={action}
			/>
			{policyQuery.isError && (
				<ErrorAlert
					error={policyQuery.error}
					actions={
						<RetryButton
							size="sm"
							variant="outline"
							aria-label="Retry loading the workspace reuse policy"
							isRetrying={policyQuery.isFetching}
							onRetry={() => {
								void policyQuery.refetch();
							}}
						/>
					}
				/>
			)}
		</div>
	);
};
