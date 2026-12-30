// This file is fork code: the fork-chat-recall experiment's organization chat
// recall form on the Coder Agents settings page.

import { useFormik } from "formik";
import isEqual from "lodash/isEqual";
import { useRef, useState } from "react";
import { getErrorMessage } from "#/api/errors";
import type {
	AIProvider,
	ForkChatRecall,
	ForkChatRecallSettings as RecallSettings,
} from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { Button } from "#/components/Button/Button";
import { ConfirmDialog } from "#/components/Dialog/ConfirmDialog/ConfirmDialog";
import { FormField } from "#/components/FormField/FormField";
import { Loader } from "#/components/Loader/Loader";
import { SelectItem } from "#/components/Select/Select";
import { SelectField } from "#/components/SelectField/SelectField";
import { useTemporarySavedState } from "#/components/TemporarySavedState/TemporarySavedState";
import { getFormHelpers } from "#/utils/formUtils";
import { AgentSettingLayout } from "./AgentSettingLayout";
import type { MutationCallbacks } from "./SubagentModelOverrideSettings";

type ForkChatRecallSettingsProps = {
	recall: ForkChatRecall | undefined;
	providers: readonly AIProvider[] | undefined;
	isLoading: boolean;
	loadError: unknown;
	canEdit: boolean;
	onSave: (req: RecallSettings, options: MutationCallbacks) => void;
	isSaving: boolean;
	saveError: unknown;
	onTurnOff: (options: MutationCallbacks) => void;
	isTurningOff: boolean;
};

/** Keeps the form usable when a refetch fails. */
export const ForkChatRecallSettings: React.FC<ForkChatRecallSettingsProps> = ({
	recall,
	providers,
	isLoading,
	loadError,
	...formProps
}) => {
	if (isLoading) {
		return <Loader label="Loading chat recall setting" />;
	}
	if (!recall || !providers) {
		return <ErrorAlert error={loadError} />;
	}
	return (
		<div className="flex flex-col gap-4">
			{loadError !== null && <ErrorAlert error={loadError} />}
			<ChatRecallForm
				settings={recall.settings}
				providers={providers}
				{...formProps}
			/>
		</div>
	);
};

type ChatRecallFormProps = Omit<
	ForkChatRecallSettingsProps,
	"recall" | "providers" | "isLoading" | "loadError"
> & {
	settings: RecallSettings | null;
	providers: readonly AIProvider[];
};

/**
 * New `settings` reset the form only while it has no draft, so a refetch
 * during an edit keeps the edit until it is saved.
 */
const ChatRecallForm: React.FC<ChatRecallFormProps> = ({
	settings,
	providers,
	canEdit,
	onSave,
	isSaving,
	saveError,
	onTurnOff,
	isTurningOff,
}) => {
	const { isSavedVisible, showSavedState } = useTemporarySavedState();
	const sectionRef = useRef<HTMLDivElement>(null);
	const turnOffRef = useRef<HTMLButtonElement>(null);
	const [hasDraft, setHasDraft] = useState(false);
	const [isConfirmingTurnOff, setIsConfirmingTurnOff] = useState(false);
	const form = useFormik<RecallSettings>({
		enableReinitialize: !hasDraft,
		initialValues: settings ?? { ai_provider_id: "", embedding_model: "" },
		onSubmit: (values, { resetForm }) => {
			onSave(values, {
				onSuccess: () => {
					showSavedState();
					resetForm({ values });
					setHasDraft(false);
				},
			});
		},
	});
	const getFieldHelpers = getFormHelpers(form, saveError);
	const changeValue = (field: keyof RecallSettings, value: string) => {
		setHasDraft(
			!isEqual({ ...form.values, [field]: value }, form.initialValues),
		);
		void form.setFieldValue(field, value);
	};
	// The server accepts only these provider types, because AI Gateway forwards
	// embeddings only to them. The saved provider stays listed when it was
	// disabled since.
	const options = providers.filter(
		(provider) =>
			provider.id === settings?.ai_provider_id ||
			(provider.enabled &&
				(provider.type === "openai" || provider.type === "openai-compat")),
	);
	const isProviderDeleted =
		settings !== null &&
		!providers.some((provider) => provider.id === settings.ai_provider_id);
	const isDisabled = !canEdit || isSaving || isTurningOff;
	const isIncomplete =
		form.values.ai_provider_id === "" ||
		form.values.embedding_model.trim() === "";

	return (
		<div
			ref={sectionRef}
			tabIndex={-1}
			role="group"
			aria-label="Chat recall"
			className="outline-hidden"
		>
			<AgentSettingLayout
				title="Chat recall"
				description={
					<>
						Chat recall is {settings ? "on" : "off"}. While it is on, the server
						sends excerpts of the organization's chats to an embedding model and
						stores them in an index, and new chats get excerpts of the same
						user's earlier chats.{" "}
						{canEdit
							? "Changing the provider or the model indexes every chat again."
							: "You can view this setting but not change it."}
					</>
				}
				showSave={canEdit && form.dirty}
				isSaving={isSaving}
				isSavedVisible={isSavedVisible}
				saveDisabled={isSaving || isTurningOff || isIncomplete}
				onSubmit={form.handleSubmit}
				error={
					saveError ? (
						<p className="m-0" role="alert">
							{getErrorMessage(
								saveError,
								"Failed to save the chat recall setting.",
							)}
						</p>
					) : undefined
				}
			>
				<div className="grid w-full items-start gap-6 sm:grid-cols-2">
					<SelectField
						field={getFieldHelpers("ai_provider_id")}
						label="Provider"
						description={
							options.length === 0
								? "No OpenAI or OpenAI-compatible provider is enabled."
								: "OpenAI and OpenAI-compatible providers."
						}
						placeholder="Select a provider"
						onValueChange={(value) => changeValue("ai_provider_id", value)}
						disabled={isDisabled || options.length === 0}
					>
						{isProviderDeleted && (
							<SelectItem value={settings.ai_provider_id}>
								Deleted provider
							</SelectItem>
						)}
						{options.map((provider) => (
							<SelectItem key={provider.id} value={provider.id}>
								{provider.display_name || provider.name}
								{!provider.enabled && " (disabled)"}
							</SelectItem>
						))}
					</SelectField>
					<FormField
						field={getFieldHelpers("embedding_model")}
						label="Embedding model"
						description="The name of the model at the provider."
						onChange={(event) =>
							changeValue("embedding_model", event.target.value)
						}
						disabled={!canEdit}
						// Keeps the focus when Enter submits the form.
						readOnly={isSaving || isTurningOff}
						maxLength={200}
						autoComplete="off"
					/>
				</div>
				{settings && canEdit && (
					<Button
						ref={turnOffRef}
						type="button"
						variant="outline"
						disabled={isSaving || isTurningOff}
						onClick={() => setIsConfirmingTurnOff(true)}
					>
						Turn off
					</Button>
				)}
			</AgentSettingLayout>
			<ConfirmDialog
				type="delete"
				open={isConfirmingTurnOff}
				title="Turn off chat recall?"
				description="This deletes the recall index of every user in the organization. The chats stay. If you turn recall on again, the chats are indexed from the start, except those that users removed."
				confirmText="Turn off"
				confirmLoading={isTurningOff}
				onConfirm={() =>
					onTurnOff({
						onSuccess: () => {
							setIsConfirmingTurnOff(false);
							setHasDraft(false);
						},
					})
				}
				onClose={() => {
					if (!isTurningOff) {
						setIsConfirmingTurnOff(false);
					}
				}}
				onCloseAutoFocus={(event) => {
					event.preventDefault();
					// The button is gone once recall is off.
					(turnOffRef.current ?? sectionRef.current)?.focus();
				}}
			/>
		</div>
	);
};
