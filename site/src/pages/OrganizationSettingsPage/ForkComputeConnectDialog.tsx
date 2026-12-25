import { useFormik } from "formik";
import { useMutation, useQueryClient } from "react-query";
import * as Yup from "yup";
import { updateComputeInventory } from "#/api/queries/forkCompute";
import type {
	ForkComputeInstance,
	ForkComputeProfile,
} from "#/api/typesGenerated";
import { Alert, AlertDescription } from "#/components/Alert/Alert";
import { FormField } from "#/components/FormField/FormField";
import { SelectItem } from "#/components/Select/Select";
import { SelectField } from "#/components/SelectField/SelectField";
import { toast } from "#/components/Toaster/toast";
import { getFormHelpers } from "#/utils/formUtils";
import {
	type ComputeDialogProps,
	FormDialog,
	formatSettings,
	nameSchema,
	SettingsField,
	settingsSchema,
} from "./ForkComputeFormDialog";

/** Starting points for known types. Other types start from an empty object. */
const instanceSettings: Record<string, object> = {
	"git/v1": { repositories: [{ name: "sample", push_branches: ["tasks/a"] }] },
};

const profileKey = ({ name, version }: ForkComputeProfile) =>
	`${name}@${version}`;

type ConnectInstanceDialogProps = ComputeDialogProps & {
	profiles: readonly ForkComputeProfile[];
	/**
	 * A disconnected instance to attach to a higher version of its profile, or
	 * undefined to connect a new one.
	 */
	instance: ForkComputeInstance | undefined;
};

/** Connects a new instance or reconnects a disconnected one. */
export const ConnectInstanceDialog: React.FC<ConnectInstanceDialogProps> = ({
	organizationId,
	profiles,
	instance,
	onClose,
	onCloseAutoFocus,
}) => {
	const queryClient = useQueryClient();
	const connect = useMutation(
		updateComputeInventory(queryClient, organizationId),
	);
	const options = instance
		? profiles.filter(
				(profile) =>
					profile.name === instance.profile &&
					profile.version > instance.version,
			)
		: profiles;
	const findProfile = (key: string) =>
		options.find((profile) => profileKey(profile) === key);
	const settingsFor = (key: string) =>
		formatSettings(instanceSettings[findProfile(key)?.type ?? ""]);
	const initialProfile = options.length === 1 ? profileKey(options[0]) : "";
	const form = useFormik({
		initialValues: {
			name: instance?.name ?? "",
			profile: initialProfile,
			settings: settingsFor(initialProfile),
		},
		validationSchema: Yup.object({
			name: nameSchema("Name"),
			profile: Yup.string().required("Profile is required."),
			settings: settingsSchema,
		}),
		onSubmit: ({ name, profile: key, settings }) => {
			const profile = findProfile(key);
			if (!profile) {
				return;
			}
			connect.mutate(
				{
					action: "connect",
					instance: {
						id: instance?.id,
						name,
						profile: profile.name,
						version: profile.version,
						settings: JSON.parse(settings),
					},
				},
				{
					onSuccess: () => {
						toast.success(
							instance ? "Resource reconnected." : "Resource connected.",
						);
						onClose();
					},
				},
			);
		},
	});
	const getFieldHelpers = getFormHelpers(form);
	return (
		<FormDialog
			title={instance ? `Reconnect ${instance.name}` : "Connect resource"}
			description={
				instance
					? "Attach this resource to a higher version of its profile. Access that was removed when it was disconnected must be granted again."
					: "Add an external service to this organization. Coder does not install or run it."
			}
			submitLabel={instance ? "Reconnect" : "Connect"}
			disabled={options.length === 0}
			isSubmitting={connect.isPending}
			error={connect.error}
			rejectedMessage="The server rejected this resource. Check that its name is unique and that the profile allows these settings."
			onSubmit={form.handleSubmit}
			onClose={onClose}
			onCloseAutoFocus={onCloseAutoFocus}
		>
			{options.length === 0 && (
				<Alert severity="info">
					<AlertDescription>
						{instance
							? `Approve a version of ${instance.profile} higher than ${instance.version} first.`
							: "Approve a profile first."}
					</AlertDescription>
				</Alert>
			)}
			{!instance && (
				<FormField
					field={getFieldHelpers("name")}
					label="Name"
					placeholder="engineering"
					autoComplete="off"
					required
					disabled={connect.isPending}
				/>
			)}
			<SelectField
				field={getFieldHelpers("profile")}
				label="Profile"
				placeholder="Select a profile"
				required
				disabled={connect.isPending || options.length === 0}
				onValueChange={(profile) =>
					form.setValues({
						...form.values,
						profile,
						// Replace only an untouched sample, never edited settings.
						settings:
							form.values.settings === settingsFor(form.values.profile)
								? settingsFor(profile)
								: form.values.settings,
					})
				}
			>
				{options.map((profile) => (
					<SelectItem key={profileKey(profile)} value={profileKey(profile)}>
						{profile.name} v{profile.version} ({profile.type})
					</SelectItem>
				))}
			</SelectField>
			<SettingsField
				field={getFieldHelpers("settings")}
				disabled={connect.isPending}
			/>
		</FormDialog>
	);
};
