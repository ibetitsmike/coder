// This file is fork code: the fork-chat-recall experiment's settings page,
// where a user sees which of their chats the recall index holds and takes
// chats out of it.

import { useId } from "react";
import { Navigate, useSearchParams } from "react-router";
import { OrganizationField } from "#/components/OrganizationAutocomplete/OrganizationAutocomplete";
import { useAuthenticated } from "#/hooks/useAuthenticated";
import {
	getMemberOrganizations,
	useDashboard,
} from "#/modules/dashboard/useDashboard";
import {
	orgSearchParam,
	selectOrganization,
} from "#/pages/AISettingsPage/MCPServersPage/organizationParam";
import { SectionHeader } from "../../components/SectionHeader";
import { ForkChatRecallTable } from "./ForkChatRecallTable";

const ForkChatRecallPage: React.FC = () => {
	const { user } = useAuthenticated();
	const { experiments, organizations } = useDashboard();
	const [searchParams, setSearchParams] = useSearchParams();
	const memberOrganizations = getMemberOrganizations(organizations, user);
	const organization =
		memberOrganizations.length > 0
			? selectOrganization(
					memberOrganizations,
					searchParams.get(orgSearchParam),
				)
			: undefined;
	const organizationFieldId = useId();

	if (!experiments.includes("fork-chat-recall")) {
		return <Navigate to="/agents/settings" replace />;
	}

	return (
		<div className="flex flex-col gap-8">
			<SectionHeader
				label="Chat recall"
				description="New chats get excerpts of your earlier chats in the same organization, so agents know what you discussed before. Chats of other users never get them. The list shows your indexed chats and those you removed."
				action={
					organization && (
						<OrganizationField
							id={organizationFieldId}
							className="w-full sm:w-72"
							organizations={memberOrganizations}
							organization={organization}
							// Leaves out the page number, which belongs to the old list.
							onChange={(org) =>
								setSearchParams({ [orgSearchParam]: org.name })
							}
							labelPosition="inline"
						/>
					)
				}
			/>
			{organization ? (
				<ForkChatRecallTable
					key={organization.id}
					organizationId={organization.id}
				/>
			) : (
				<p className="m-0 text-sm text-content-secondary">
					Join an organization to use chat recall.
				</p>
			)}
		</div>
	);
};

export default ForkChatRecallPage;
