// This file is fork code: the two switches of the fork-workspace-reuse
// experiment. Upstream's AgentSettingsGeneralPageView.tsx renders the switch of
// the user, and CoderAgentsPageView.tsx the one of the administrator.

import type React from "react";
import { useId } from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import { getErrorMessage } from "#/api/errors";
import {
	chatWorkspaceReusePolicy,
	chatWorkspaceReuseSettings,
	updateChatWorkspaceReusePolicy,
	updateChatWorkspaceReuseSettings,
} from "#/api/queries/forkWorkspaceReuse";
import { Alert, AlertDescription, AlertTitle } from "#/components/Alert/Alert";
import { Button } from "#/components/Button/Button";
import { Spinner } from "#/components/Spinner/Spinner";
import { Switch } from "#/components/Switch/Switch";
import { useForkExperiment } from "./ChatElements/tools/forkToolUtils";

/** The user's switch to use their own workspaces without a question. */
export const ForkWorkspaceReuseSettings: React.FC = () =>
	useForkExperiment("fork-workspace-reuse") ? <UserSwitch /> : null;

/** Render it only for a user who may change the deployment settings. */
export const ForkWorkspaceReusePolicySettings: React.FC = () =>
	useForkExperiment("fork-workspace-reuse") ? <PolicySwitch /> : null;

const UserSwitch: React.FC = () => {
	const queryClient = useQueryClient();
	const recordsAuthors = useForkExperiment("fork-versioned-parts");
	const settings = useQuery(chatWorkspaceReuseSettings());
	const policy = useQuery(chatWorkspaceReusePolicy());
	const mutation = useMutation(updateChatWorkspaceReuseSettings(queryClient));

	return (
		<SettingSwitch
			title="Use my workspaces without asking"
			checked={settings.data?.skip_confirmation}
			loadError={settings.error ?? policy.error}
			isFetching={settings.isFetching || policy.isFetching}
			onRetry={() => {
				void settings.refetch();
				void policy.refetch();
			}}
			isSaving={mutation.isPending}
			saveError={mutation.error}
			onChange={(checked) => mutation.mutate({ skip_confirmation: checked })}
		>
			<p className="m-0">
				When an agent asks to use a workspace that you own, the chat uses it at
				once. The chat still asks when the workspace belongs to someone else, or
				when the newest message is not yours, for example from an automation.
			</p>
			{policy.data?.require_confirmation && (
				<p className="m-0 text-content-warning">
					An administrator requires the question, so this has no effect now.
				</p>
			)}
			{!recordsAuthors && (
				<p className="m-0 text-content-warning">
					This needs the experiment <code>fork-versioned-parts</code>, which is
					off, so this has no effect now.
				</p>
			)}
		</SettingSwitch>
	);
};

const PolicySwitch: React.FC = () => {
	const queryClient = useQueryClient();
	const policy = useQuery(chatWorkspaceReusePolicy());
	const mutation = useMutation(updateChatWorkspaceReusePolicy(queryClient));

	return (
		<SettingSwitch
			title="Always ask before a chat uses an existing workspace"
			checked={policy.data?.require_confirmation}
			loadError={policy.error}
			isFetching={policy.isFetching}
			onRetry={() => void policy.refetch()}
			isSaving={mutation.isPending}
			saveError={mutation.error}
			onChange={(checked) => mutation.mutate({ require_confirmation: checked })}
		>
			<p className="m-0">
				Users can choose to skip the question for their own workspaces. While
				this is on, their choice is kept but has no effect.
			</p>
		</SettingSwitch>
	);
};

type SettingSwitchProps = {
	title: string;
	/** Undefined until the setting has loaded. */
	checked: boolean | undefined;
	loadError: Error | null;
	isFetching: boolean;
	onRetry: () => void;
	isSaving: boolean;
	saveError: Error | null;
	onChange: (checked: boolean) => void;
	/** The description, with notes about when the setting has no effect. */
	children: React.ReactNode;
};

/** Shows the value that the server confirmed, also while a save runs. */
const SettingSwitch: React.FC<SettingSwitchProps> = ({
	title,
	checked,
	loadError,
	isFetching,
	onRetry,
	isSaving,
	saveError,
	onChange,
	children,
}) => {
	const titleId = useId();
	const descriptionId = useId();
	const isLoading = checked === undefined && isFetching;

	return (
		<div className="flex flex-col gap-2">
			<h3
				id={titleId}
				className="m-0 text-sm font-semibold text-content-primary"
			>
				{title}
			</h3>
			<div className="flex items-center justify-between gap-4">
				<div
					id={descriptionId}
					className="flex flex-1 flex-col gap-1 text-xs text-content-secondary"
				>
					{children}
				</div>
				<Spinner
					size="sm"
					loading={isLoading || isSaving}
					label={isSaving ? `Saving: ${title}` : `Loading: ${title}`}
				/>
				{checked !== undefined && (
					<Switch
						checked={checked}
						// Unlike disabled, this keeps the focus during a save.
						aria-disabled={isSaving}
						onCheckedChange={(next) => {
							if (!isSaving) {
								onChange(next);
							}
						}}
						aria-labelledby={titleId}
						aria-describedby={descriptionId}
					/>
				)}
			</div>
			{loadError && (
				<Alert
					severity="error"
					actions={
						<Button
							size="sm"
							variant="subtle"
							disabled={isFetching}
							onClick={onRetry}
						>
							Retry
						</Button>
					}
				>
					<AlertTitle>Couldn't load the current setting</AlertTitle>
					<AlertDescription>
						{getErrorMessage(loadError, "Something went wrong.")}
					</AlertDescription>
				</Alert>
			)}
			{saveError && (
				<p role="alert" className="m-0 text-xs text-content-destructive">
					{getErrorMessage(saveError, "Failed to save this setting.")}
				</p>
			)}
		</div>
	);
};
