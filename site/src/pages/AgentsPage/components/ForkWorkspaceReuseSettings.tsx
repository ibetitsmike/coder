// This file is fork code: the fork-workspace-reuse experiment's personal
// confirmation preference, rendered in the general agent settings.

import { useContext, useId } from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import { getErrorDetail, getErrorMessage } from "#/api/errors";
import {
	myWorkspaceReuseConfirmation,
	updateMyWorkspaceReusePreferenceMutation,
} from "#/api/queries/forkWorkspaceReuse";
import type { Organization } from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { RetryButton } from "#/components/RetryButton/RetryButton";
import { Skeleton } from "#/components/Skeleton/Skeleton";
import { Switch } from "#/components/Switch/Switch";
import { toast } from "#/components/Toaster/toast";
import { useAuthenticated } from "#/hooks/useAuthenticated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { getMemberOrganizations } from "#/modules/dashboard/useDashboard";

/**
 * Renders the current user's workspace reuse confirmation preference for each
 * organization they belong to, when fork-workspace-reuse is on.
 */
export const ForkWorkspaceReuseSettings: React.FC = () => {
	// The upstream view's stories mount it without a DashboardProvider, so a
	// missing dashboard counts as the experiment off.
	const dashboard = useContext(DashboardContext);
	if (!dashboard?.experiments.includes("fork-workspace-reuse")) {
		return null;
	}
	return (
		<ForkWorkspaceReuseOrganizations organizations={dashboard.organizations} />
	);
};

const ForkWorkspaceReuseOrganizations: React.FC<{
	organizations: readonly Organization[];
}> = ({ organizations }) => {
	const { user } = useAuthenticated();
	const memberOrganizations = getMemberOrganizations(organizations, user);
	if (memberOrganizations.length === 0) {
		return null;
	}
	const showOrganizationName = memberOrganizations.length > 1;
	return (
		<div className="space-y-2">
			<h3 className="m-0 text-sm font-semibold text-content-primary">
				Ask before a chat attaches an existing workspace
			</h3>
			<p className="m-0 text-xs text-content-secondary">
				When a chat asks to reuse one of your workspaces, show the workspace and
				wait for your approval. Turn this off to let chats attach eligible
				workspaces without asking.
			</p>
			{memberOrganizations.map((organization) => (
				<ForkWorkspaceReuseOrganizationRow
					key={organization.id}
					organization={organization}
					showOrganizationName={showOrganizationName}
				/>
			))}
		</div>
	);
};

const ForkWorkspaceReuseOrganizationRow: React.FC<{
	organization: Organization;
	showOrganizationName: boolean;
}> = ({ organization, showOrganizationName }) => {
	const noteId = useId();
	const queryClient = useQueryClient();
	const confirmationQuery = useQuery(
		myWorkspaceReuseConfirmation(organization.id),
	);
	const updateMutation = useMutation({
		...updateMyWorkspaceReusePreferenceMutation(queryClient, organization.id),
		onError: (error) => {
			toast.error(
				getErrorMessage(
					error,
					"Failed to save your workspace reuse preference.",
				),
				{ description: getErrorDetail(error) },
			);
		},
	});
	const organizationName =
		organization.display_name || organization.name || "your organization";
	const label = showOrganizationName
		? `Ask before attaching workspaces in ${organizationName}`
		: "Ask before attaching workspaces";

	let control: React.ReactNode = null;
	let note: string | undefined;
	const confirmation = confirmationQuery.data;
	if (confirmationQuery.isPending) {
		control = <Skeleton className="h-5 w-9" />;
	} else if (confirmation) {
		// The organization's mandate wins over the member's preference, so the
		// switch shows the policy in force and cannot be turned off.
		const asks = updateMutation.isPending
			? !updateMutation.variables.skip_confirmation
			: !confirmation.skip_requested;
		if (confirmation.mandated) {
			note = "Your organization requires confirmation.";
		}
		control = (
			<Switch
				aria-label={label}
				aria-describedby={note ? noteId : undefined}
				checked={confirmation.mandated || asks}
				disabled={confirmation.mandated || updateMutation.isPending}
				onCheckedChange={(checked) =>
					updateMutation.mutate({ skip_confirmation: !checked })
				}
			/>
		);
	}

	return (
		<div className="space-y-2">
			<div className="flex items-center justify-between gap-4">
				<div className="flex-1 text-xs text-content-secondary">
					{showOrganizationName && (
						<p className="m-0 font-medium text-content-primary">
							{organizationName}
						</p>
					)}
					{note && (
						<p id={noteId} className="m-0">
							{note}
						</p>
					)}
				</div>
				{control}
			</div>
			{confirmationQuery.isError && (
				<ErrorAlert
					error={confirmationQuery.error}
					actions={
						<RetryButton
							size="sm"
							variant="outline"
							aria-label="Retry loading your workspace reuse preference"
							isRetrying={confirmationQuery.isFetching}
							onRetry={() => {
								void confirmationQuery.refetch();
							}}
						/>
					}
				/>
			)}
		</div>
	);
};
