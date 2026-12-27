// This file is fork code: the fork-runaway-guard experiment's organization
// settings form on the Coder Agents settings page.

import { useFormik } from "formik";
import isEqual from "lodash/isEqual";
import { useState } from "react";
import { getErrorMessage } from "#/api/errors";
import {
	type ForkOrganizationRunawaySettings,
	type ForkOrganizationRunawaySettingsResponse,
	type ForkRunawayMode,
	type ForkRunawaySettingValues,
	MaxForkRunawayCreationLimit,
	MaxForkRunawayThreshold,
	MinForkRunawayThreshold,
} from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { FormField } from "#/components/FormField/FormField";
import { Loader } from "#/components/Loader/Loader";
import { useTemporarySavedState } from "#/components/TemporarySavedState/TemporarySavedState";
import { getFormHelpers } from "#/utils/formUtils";
import { AgentSettingLayout } from "./AgentSettingLayout";
import { OptionGroup } from "./ForkTokenBudgetSettings";
import type { MutationCallbacks } from "./SubagentModelOverrideSettings";

type NumberField = Exclude<keyof ForkRunawaySettingValues, "mode">;

/** An unset mode uses the default, as an empty number does. */
type FormValues = Record<NumberField, string> & { mode?: ForkRunawayMode };

type NumberConfig = {
	field: NumberField;
	label: string;
	description?: string;
	min: number;
	max: number;
};

type NumberGroup = {
	legend: string;
	description: string;
	fields: readonly NumberConfig[];
};

const modeOptions = [
	{
		value: "observe",
		label: "Observe",
		description:
			"Counts repeated tool calls, and records in the metrics and the log where a hint or a pause would come. Agents and users see nothing.",
	},
	{
		value: "pause",
		label: "Pause",
		description:
			"Also sends the agent a hint, and later pauses the chat until its user sends a message.",
	},
	{
		value: "off",
		label: "Off",
		description:
			"Does not count repeated tool calls. The creation limits stay on.",
	},
] as const;

const ruleGroup = (
	rule: "same_result" | "same_failure" | "same_failure_slow" | "no_new_command",
	legend: string,
	description: string,
): NumberGroup => ({
	legend,
	description,
	fields: [
		{
			field: `${rule}_hint`,
			label: "Hint",
			min: MinForkRunawayThreshold,
			max: MaxForkRunawayThreshold - 1,
		},
		{
			field: `${rule}_pause`,
			label: "Pause",
			min: MinForkRunawayThreshold + 1,
			max: MaxForkRunawayThreshold,
		},
	],
});

const ruleGroups: readonly NumberGroup[] = [
	ruleGroup(
		"same_result",
		"Same result",
		"Runs of the same command with the same result.",
	),
	ruleGroup(
		"same_failure",
		"Same failure",
		"Runs of the same command with the same failure.",
	),
	ruleGroup(
		"same_failure_slow",
		"Same slow failure",
		"The same failure of calls that take 20 seconds or more.",
	),
	ruleGroup(
		"no_new_command",
		"No new command",
		"Fast calls in a row that repeat only recent commands.",
	),
];

const creationFields: readonly NumberConfig[] = [
	{
		field: "max_chats_per_root_chat",
		label: "Chats per root chat",
		description: "Chats that one root chat and its subagents create.",
		min: 1,
		max: MaxForkRunawayCreationLimit,
	},
	{
		field: "max_chats_per_user",
		label: "Chats per user",
		description: "Chats that the agents and automations of one user create.",
		min: 1,
		max: MaxForkRunawayCreationLimit,
	},
	{
		field: "max_workspaces_per_root_chat",
		label: "Workspaces per root chat",
		description: "Workspaces that one root chat and its subagents create.",
		min: 1,
		max: MaxForkRunawayCreationLimit,
	},
	{
		field: "max_workspaces_per_user",
		label: "Workspaces per user",
		description:
			"Workspaces that the agents and automations of one user create.",
		min: 1,
		max: MaxForkRunawayCreationLimit,
	},
];

const numberFields = [
	...ruleGroups.flatMap((group) => group.fields),
	...creationFields,
];

const toFormValues = (
	settings: ForkOrganizationRunawaySettings,
): FormValues => {
	const text = (field: NumberField) => settings[field]?.toString() ?? "";
	return {
		mode: settings.mode,
		same_result_hint: text("same_result_hint"),
		same_result_pause: text("same_result_pause"),
		same_failure_hint: text("same_failure_hint"),
		same_failure_pause: text("same_failure_pause"),
		same_failure_slow_hint: text("same_failure_slow_hint"),
		same_failure_slow_pause: text("same_failure_slow_pause"),
		no_new_command_hint: text("no_new_command_hint"),
		no_new_command_pause: text("no_new_command_pause"),
		max_chats_per_root_chat: text("max_chats_per_root_chat"),
		max_chats_per_user: text("max_chats_per_user"),
		max_workspaces_per_root_chat: text("max_workspaces_per_root_chat"),
		max_workspaces_per_user: text("max_workspaces_per_user"),
	};
};

const toRequest = (values: FormValues): ForkOrganizationRunawaySettings => {
	const numbers: Partial<Record<NumberField, number>> = {};
	for (const { field } of numberFields) {
		const value = values[field].trim();
		if (value !== "") {
			numbers[field] = Number(value);
		}
	}
	return values.mode ? { mode: values.mode, ...numbers } : numbers;
};

const validate = (values: FormValues) => {
	const errors: Partial<Record<NumberField, string>> = {};
	for (const { field, min, max } of numberFields) {
		const value = values[field].trim();
		const parsed = Number(value);
		if (
			value !== "" &&
			(!/^\d+$/.test(value) || parsed < min || parsed > max)
		) {
			errors[field] = `Enter a whole number from ${min} to ${max}.`;
		}
	}
	for (const { fields } of ruleGroups) {
		const [hint, pause] = fields.map(({ field }) => field);
		if (
			values[hint].trim() !== "" &&
			values[pause].trim() !== "" &&
			!errors[hint] &&
			!errors[pause] &&
			Number(values[hint]) >= Number(values[pause])
		) {
			// Only a touched field shows its error, so both of them get one.
			errors[hint] = "The hint must be below the pause.";
			errors[pause] = "The pause must be above the hint.";
		}
	}
	return errors;
};

type ForkRunawaySettingsFormProps = {
	settings: ForkOrganizationRunawaySettingsResponse | undefined;
	isLoading: boolean;
	loadError: unknown;
	canEdit: boolean;
	onSave: (
		req: ForkOrganizationRunawaySettings,
		options: MutationCallbacks,
	) => void;
	isSaving: boolean;
	saveError: unknown;
};

/**
 * Shows an organization's runaway settings next to the default values and the
 * values in force, and lets editors change them.
 */
export const ForkRunawaySettingsForm: React.FC<
	ForkRunawaySettingsFormProps
> = ({ settings, isLoading, loadError, ...formProps }) => {
	if (isLoading) {
		return <Loader label="Loading runaway settings" />;
	}
	if (!settings) {
		return <ErrorAlert error={loadError} />;
	}
	return (
		<div className="flex flex-col gap-4">
			{loadError !== null && <ErrorAlert error={loadError} />}
			<RunawayForm settings={settings} {...formProps} />
		</div>
	);
};

type RunawayFormProps = Omit<
	ForkRunawaySettingsFormProps,
	"settings" | "isLoading" | "loadError"
> & {
	settings: ForkOrganizationRunawaySettingsResponse;
};

const RunawayForm: React.FC<RunawayFormProps> = ({
	settings,
	canEdit,
	onSave,
	isSaving,
	saveError,
}) => {
	const { isSavedVisible, showSavedState } = useTemporarySavedState();
	const [hasDraft, setHasDraft] = useState(false);
	const form = useFormik<FormValues>({
		// A refetch updates an unedited form but must not discard a draft.
		enableReinitialize: !hasDraft,
		validateOnMount: true,
		initialValues: toFormValues(settings.organization),
		validate,
		onSubmit: (values, { resetForm }) => {
			const request = toRequest(values);
			onSave(request, {
				onSuccess: () => {
					showSavedState();
					resetForm({ values: toFormValues(request) });
					setHasDraft(false);
				},
			});
		},
	});
	const getFieldHelpers = getFormHelpers(form, saveError);
	const changeValue = <K extends keyof FormValues>(
		field: K,
		value: FormValues[K],
	) => {
		setHasDraft(
			!isEqual({ ...form.values, [field]: value }, form.initialValues),
		);
		void form.setFieldValue(field, value);
	};
	const isDisabled = !canEdit || isSaving;
	const thresholdPrefix =
		settings.effective.mode === "off"
			? "In force when the detection is on"
			: "In force";

	const renderFields = (
		fields: readonly NumberConfig[],
		inForcePrefix: string,
	) => (
		<div className="grid gap-6 sm:grid-cols-2">
			{fields.map(({ field, label, description }) => (
				<FormField
					key={field}
					field={getFieldHelpers(field)}
					onChange={(event) => changeValue(field, event.target.value)}
					label={label}
					description={
						<>
							{description && <p className="m-0">{description}</p>}
							<p className="m-0">
								Default: {settings.default[field]}. {inForcePrefix}:{" "}
								{settings.effective[field]}.
							</p>
						</>
					}
					// A text input keeps what was typed: a number input reports
					// unparsable text as empty, which would silently unset the value.
					type="text"
					inputMode="numeric"
					placeholder="Not set"
					disabled={isDisabled}
				/>
			))}
		</div>
	);

	return (
		<AgentSettingLayout
			title="Runaway protection"
			description={
				<>
					Finds chats that repeat the same tool calls, and limits how many chats
					and workspaces agents create.{" "}
					{canEdit
						? "Leave a field empty to use its default."
						: "You can view these settings but not change them."}
				</>
			}
			showSave={canEdit && form.dirty}
			isSaving={isSaving}
			isSavedVisible={isSavedVisible}
			saveDisabled={isSaving || !form.isValid}
			onSubmit={form.handleSubmit}
			error={
				saveError ? (
					<p className="m-0" role="alert">
						{getErrorMessage(saveError, "Failed to save runaway settings.")}
					</p>
				) : undefined
			}
		>
			<div className="flex w-full flex-col gap-8">
				<OptionGroup
					name="mode"
					legend="Detection of repeated tool calls"
					hint="A change applies from the next turn of each chat."
					options={modeOptions}
					value={form.values.mode ?? settings.effective.mode}
					onChange={(mode) => changeValue("mode", mode)}
					disabled={isDisabled}
				/>
				<div className="flex flex-col gap-6">
					<p className="m-0 text-xs text-content-secondary">
						The number of calls at which a hint or a pause comes, or would come
						in Observe. The hint must be below the pause. If you set only one of
						them, your value wins, and the default of the other one moves out of
						its way.
					</p>
					{ruleGroups.map(({ legend, description, fields }) => (
						<Fieldset key={legend} legend={legend} description={description}>
							{renderFields(fields, thresholdPrefix)}
						</Fieldset>
					))}
				</div>
				<Fieldset
					legend="Creation limits per hour"
					description="These limits stay on when the detection is off. Chats and workspaces that a person creates do not count."
				>
					{renderFields(creationFields, "In force")}
				</Fieldset>
			</div>
		</AgentSettingLayout>
	);
};

type FieldsetProps = {
	legend: string;
	description: string;
	children: React.ReactNode;
};

const Fieldset: React.FC<FieldsetProps> = ({
	legend,
	description,
	children,
}) => (
	<fieldset className="m-0 min-w-0 border-0 p-0">
		<legend className="p-0 text-sm font-medium text-content-primary">
			{legend}
		</legend>
		<p className="mt-0 mb-3 text-xs text-content-secondary">{description}</p>
		{children}
	</fieldset>
);
