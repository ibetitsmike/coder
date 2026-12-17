// This file is fork code: the fork-model-preferences experiment's settings
// page, where a user favorites, hides and restores the models of an
// organization.

import { useMutation, useQuery, useQueryClient } from "react-query";
import { Navigate } from "react-router";
import { getErrorMessage } from "#/api/errors";
import { chatModels } from "#/api/queries/chats";
import {
	chatModelPreferences,
	updateChatModelPreferenceMutation,
} from "#/api/queries/forkChatModelPreferences";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { Button } from "#/components/Button/Button";
import {
	getOrganizationLabel,
	OrganizationAutocomplete,
} from "#/components/OrganizationAutocomplete/OrganizationAutocomplete";
import {
	Table,
	TableBody,
	TableCell,
	TableHead,
	TableHeader,
	TableRow,
} from "#/components/Table/Table";
import { TableEmpty } from "#/components/TableEmpty/TableEmpty";
import { TableLoader } from "#/components/TableLoader/TableLoader";
import { toast } from "#/components/Toaster/toast";
import { useSearchParamsKey } from "#/hooks/useSearchParamsKey";
import {
	arrangeForkModelOptions,
	ForkModelOptionActions,
} from "#/modules/aiModels/ForkModelPreferences";
import { useDashboard } from "#/modules/dashboard/useDashboard";
import {
	modelOrganizationSearchParam,
	selectModelOrganization,
} from "#/pages/AISettingsPage/ModelsPage/organizationModels";
import { SectionHeader } from "../../components/SectionHeader";
import { resolveModelSelector } from "../../utils/modelOptions";

const ForkModelPreferencesPage: React.FC = () => {
	const { experiments, organizations } = useDashboard();
	const isEnabled = experiments.includes("fork-model-preferences");
	const organizationParam = useSearchParamsKey({
		key: modelOrganizationSearchParam,
		replace: false,
	});
	const { organization } = selectModelOrganization(
		organizations,
		organizationParam.value,
	);
	const organizationId = organization?.id ?? "";
	const queryClient = useQueryClient();

	const modelsQuery = useQuery({
		...chatModels(organizationId),
		enabled: isEnabled && organizationId !== "",
	});
	const preferencesQuery = useQuery({
		...chatModelPreferences(organizationId),
		enabled: isEnabled && organizationId !== "",
	});
	const saveMutation = useMutation({
		...updateChatModelPreferenceMutation(queryClient),
		onError: (error) => {
			toast.error(
				getErrorMessage(error, "Failed to save the model preference."),
			);
		},
	});

	if (!isEnabled) {
		return <Navigate to="/agents/settings" replace />;
	}

	// The same options as the chat picker: enabled models of available
	// providers that the caller may use in the organization.
	const { options, isModelCatalogLoading } = resolveModelSelector(
		organizationId,
		modelsQuery,
	);
	const values = new Map(
		(preferencesQuery.data ?? []).map((pref) => [
			pref.model_id,
			pref.preference,
		]),
	);
	const { favorites, others } = arrangeForkModelOptions(
		options,
		values,
		true,
		undefined,
	);
	const error = modelsQuery.error ?? preferencesQuery.error;

	let tableBody: React.ReactNode;
	if (isModelCatalogLoading || preferencesQuery.isLoading) {
		tableBody = <TableLoader />;
	} else if (options.length === 0) {
		tableBody = (
			<TableEmpty message="No models are available in this organization." />
		);
	} else {
		tableBody = [...favorites, ...others].map((option) => {
			const preference = values.get(option.id);
			return (
				<TableRow key={option.id}>
					<TableCell>
						<div className="font-medium text-content-primary">
							{option.displayName}
						</div>
						<div className="text-content-secondary">
							{option.providerLabel ?? option.provider}
						</div>
					</TableCell>
					<TableCell>
						<ForkModelOptionActions
							modelName={option.displayName}
							preference={preference}
							onChange={(next) =>
								saveMutation.mutate({
									organizationId,
									modelId: option.id,
									preference: next,
								})
							}
						/>
					</TableCell>
				</TableRow>
			);
		});
	}

	return (
		<div className="flex flex-col gap-8">
			<SectionHeader
				label="Model preferences"
				description="Favorite models are listed first in the chat model picker. Hidden models are left out until you choose Show all. These preferences apply to you in this organization on every device and do not change which models you can use."
			/>
			{organizations.length > 1 && organization && (
				<OrganizationAutocomplete
					value={organization}
					options={organizations}
					ariaLabel={`Organization ${getOrganizationLabel(organization, organizations)}`}
					triggerClassName="w-60"
					optionsTabbable
					onChange={(next) => {
						if (next) {
							organizationParam.setValue(next.name);
						}
					}}
				/>
			)}
			{Boolean(error) && (
				<div className="flex flex-col gap-2">
					<ErrorAlert error={error} />
					<Button
						disabled={modelsQuery.isFetching || preferencesQuery.isFetching}
						onClick={() => {
							if (modelsQuery.isError) {
								void modelsQuery.refetch();
							}
							if (preferencesQuery.isError) {
								void preferencesQuery.refetch();
							}
						}}
						size="sm"
						type="button"
						variant="outline"
						className="self-start"
					>
						Retry
					</Button>
				</div>
			)}
			{!modelsQuery.isLoadingError && !preferencesQuery.isLoadingError && (
				<Table aria-label="Model preferences">
					<TableHeader>
						<TableRow>
							<TableHead className="w-full">Model</TableHead>
							<TableHead className="whitespace-nowrap">Actions</TableHead>
						</TableRow>
					</TableHeader>
					<TableBody size="lg">{tableBody}</TableBody>
				</Table>
			)}
		</div>
	);
};

export default ForkModelPreferencesPage;
