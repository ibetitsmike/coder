import { useFormik } from "formik";
import { useMutation, useQueryClient } from "react-query";
import * as Yup from "yup";
import { updateComputeInventory } from "#/api/queries/forkCompute";
import type { ForkComputeProfile } from "#/api/typesGenerated";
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
const profileSettings: Record<string, object> = {
	"git/v1": { endpoint: "https://git.example.org" },
	"terraform-modules/v1": {
		host: "modules.example.org",
		policy: "private",
		quota_bytes: 104857600,
	},
	"static-site/v1": { site: "handbook" },
	"server-app/v1": { site: "handbook" },
};

type ApproveProfileDialogProps = ComputeDialogProps & {
	profiles: readonly ForkComputeProfile[];
	types: readonly string[];
};

/** Approves a new profile, or a higher version of an existing one. */
export const ApproveProfileDialog: React.FC<ApproveProfileDialogProps> = ({
	organizationId,
	profiles,
	types,
	onClose,
	onCloseAutoFocus,
}) => {
	const queryClient = useQueryClient();
	const approve = useMutation(
		updateComputeInventory(queryClient, organizationId),
	);
	const latestVersion = (name: string) =>
		Math.max(
			0,
			...profiles
				.filter((profile) => profile.name === name)
				.map((profile) => profile.version),
		);
	const form = useFormik({
		initialValues: {
			type: types[0] ?? "",
			name: "",
			version: 1,
			operator: "",
			limits: "",
			settings: formatSettings(profileSettings[types[0] ?? ""]),
		},
		validationSchema: Yup.object({
			type: Yup.string().required("Type is required."),
			name: nameSchema("Name"),
			version: Yup.number()
				.required("Version is required.")
				.integer("Version must be a whole number.")
				.when("name", ([name], schema) => {
					const latest = latestVersion(name ?? "");
					return schema.min(
						latest + 1,
						latest > 0
							? `Version ${latest} is already approved. Use a higher version.`
							: "Version must be at least 1.",
					);
				}),
			operator: nameSchema("Operator"),
			limits: Yup.string().max(128, "Limits can have up to 128 characters."),
			settings: settingsSchema,
		}),
		onSubmit: ({ settings, ...values }) =>
			approve.mutate(
				{
					action: "approve",
					profile: {
						...values,
						settings: JSON.parse(settings),
					},
				},
				{
					onSuccess: () => {
						toast.success("Profile approved.");
						onClose();
					},
				},
			),
	});
	const getFieldHelpers = getFormHelpers(form);
	return (
		<FormDialog
			title="Approve profile"
			description="A profile approves one external service and its settings. Approved versions can't be changed, only replaced by a higher version."
			submitLabel="Approve"
			disabled={types.length === 0}
			isSubmitting={approve.isPending}
			error={approve.error}
			rejectedMessage="The server rejected this profile. Check that the settings match a service configured on the server, and that an existing name keeps its type."
			onSubmit={form.handleSubmit}
			onClose={onClose}
			onCloseAutoFocus={onCloseAutoFocus}
		>
			<SelectField
				field={getFieldHelpers("type")}
				label="Type"
				required
				disabled={approve.isPending}
				onValueChange={(type) =>
					form.setValues({
						...form.values,
						type,
						// Replace only an untouched sample, never edited settings.
						settings:
							form.values.settings ===
							formatSettings(profileSettings[form.values.type])
								? formatSettings(profileSettings[type])
								: form.values.settings,
					})
				}
			>
				{types.map((type) => (
					<SelectItem key={type} value={type}>
						{type}
					</SelectItem>
				))}
			</SelectField>
			<FormField
				field={getFieldHelpers("name")}
				label="Name"
				placeholder="internal"
				autoComplete="off"
				required
				disabled={approve.isPending}
			/>
			<FormField
				field={getFieldHelpers("version")}
				label="Version"
				type="number"
				min={1}
				required
				disabled={approve.isPending}
			/>
			<FormField
				field={getFieldHelpers("operator")}
				label="Operator"
				description="The team that runs the service."
				placeholder="platform"
				autoComplete="off"
				required
				disabled={approve.isPending}
			/>
			<FormField
				field={getFieldHelpers("limits")}
				label="Limits"
				description="Shown in the inventory. Coder does not enforce this text."
				placeholder="100 MiB"
				autoComplete="off"
				disabled={approve.isPending}
			/>
			<SettingsField
				field={getFieldHelpers("settings")}
				disabled={approve.isPending}
			/>
		</FormDialog>
	);
};
