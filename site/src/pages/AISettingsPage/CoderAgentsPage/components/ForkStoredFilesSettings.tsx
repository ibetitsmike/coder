// This file is fork code: the fork-chat-stored-files experiment's maximum file
// size on the Coder Agents settings page.

import { useFormik } from "formik";
import { useState } from "react";
import { getErrorMessage } from "#/api/errors";
import {
	ForkChatStoredFileMaxBytesCeiling,
	type ForkChatStoredFilesConfig,
} from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { FormField } from "#/components/FormField/FormField";
import { Loader } from "#/components/Loader/Loader";
import { useTemporarySavedState } from "#/components/TemporarySavedState/TemporarySavedState";
import { getFormHelpers } from "#/utils/formUtils";
import { AgentSettingLayout } from "./AgentSettingLayout";
import type { MutationCallbacks } from "./SubagentModelOverrideSettings";

const mib = 1024 * 1024;

const toBytes = (value: string) => Math.round(Number(value) * mib);

const validate = ({ max }: { max: string }) => {
	const bytes = toBytes(max);
	return bytes >= 1 && bytes <= ForkChatStoredFileMaxBytesCeiling
		? {}
		: {
				max: `Enter a size from 1 byte to ${ForkChatStoredFileMaxBytesCeiling / mib} MiB.`,
			};
};

type ForkStoredFilesSettingsProps = {
	setting: ForkChatStoredFilesConfig | undefined;
	isLoading: boolean;
	loadError: unknown;
	onSave: (req: ForkChatStoredFilesConfig, options: MutationCallbacks) => void;
	isSaving: boolean;
	saveError: unknown;
};

export const ForkStoredFilesSettings: React.FC<
	ForkStoredFilesSettingsProps
> = ({ setting, isLoading, loadError, ...formProps }) => {
	if (isLoading) {
		return <Loader label="Loading attached files setting" />;
	}
	if (!setting) {
		return <ErrorAlert error={loadError} />;
	}
	return (
		<div className="flex flex-col gap-4">
			{loadError !== null && <ErrorAlert error={loadError} />}
			<StoredFilesForm setting={setting} {...formProps} />
		</div>
	);
};

type StoredFilesFormProps = Omit<
	ForkStoredFilesSettingsProps,
	"setting" | "isLoading" | "loadError"
> & {
	setting: ForkChatStoredFilesConfig;
};

const StoredFilesForm: React.FC<StoredFilesFormProps> = ({
	setting,
	onSave,
	isSaving,
	saveError,
}) => {
	const { isSavedVisible, showSavedState } = useTemporarySavedState();
	const [hasDraft, setHasDraft] = useState(false);
	const form = useFormik({
		// A refetch updates an unedited form but must not discard a draft.
		enableReinitialize: !hasDraft,
		initialValues: { max: String(setting.max_bytes / mib) },
		validate,
		onSubmit: (values, { resetForm }) => {
			onSave(
				{ max_bytes: toBytes(values.max) },
				{
					onSuccess: () => {
						showSavedState();
						resetForm({ values });
						setHasDraft(false);
					},
				},
			);
		},
	});

	return (
		<AgentSettingLayout
			title="Attached files"
			description="Users can attach files that the model cannot read: other file types, and files over 10 MiB. The agent saves them into the workspace when needed."
			showSave={form.dirty}
			isSaving={isSaving}
			isSavedVisible={isSavedVisible}
			saveDisabled={isSaving || !form.isValid}
			onSubmit={form.handleSubmit}
			error={
				saveError ? (
					<p className="m-0" role="alert">
						{getErrorMessage(
							saveError,
							"Failed to save the attached files setting.",
						)}
					</p>
				) : undefined
			}
		>
			<FormField
				field={getFormHelpers(form)("max")}
				onChange={(event) => {
					setHasDraft(event.target.value !== form.initialValues.max);
					void form.setFieldValue("max", event.target.value);
				}}
				label="Maximum file size in MiB"
				description="The server holds each upload in memory. A readable file up to 10 MiB is always accepted."
				type="text"
				inputMode="decimal"
				disabled={isSaving}
			/>
		</AgentSettingLayout>
	);
};
