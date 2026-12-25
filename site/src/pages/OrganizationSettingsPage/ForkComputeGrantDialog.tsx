import { useFormik } from "formik";
import { useId } from "react";
import { useMutation, useQueryClient } from "react-query";
import * as Yup from "yup";
import { getErrorMessage } from "#/api/errors";
import { updateComputeInventory } from "#/api/queries/forkCompute";
import type {
	ForkComputeInstance,
	OrganizationMemberWithUserData,
} from "#/api/typesGenerated";
import { Alert, AlertDescription } from "#/components/Alert/Alert";
import { Autocomplete } from "#/components/Autocomplete/Autocomplete";
import { AvatarData } from "#/components/Avatar/AvatarData";
import { Button } from "#/components/Button/Button";
import { FormField } from "#/components/FormField/FormField";
import { SelectItem } from "#/components/Select/Select";
import { SelectField } from "#/components/SelectField/SelectField";
import { toast } from "#/components/Toaster/toast";
import { getFormHelpers } from "#/utils/formUtils";
import { type ComputeDialogProps, FormDialog } from "./ForkComputeFormDialog";

const scopeHelp: Record<string, string> = {
	clone: "Repository name, for example sample.",
	push: "Repository and branch, for example sample@tasks/a.",
	"module.read":
		"Module address and version, for example ops/network/aws@1.2.0.",
	"app.view": "Site name, for example handbook.",
	"app.publish": "Site name, for example handbook.",
	"app.rollback": "Site name, for example handbook.",
};

const expiryHours = [
	{ value: "1", label: "1 hour" },
	{ value: "24", label: "1 day" },
	{ value: "168", label: "7 days" },
	{ value: "720", label: "30 days" },
	{ value: "2160", label: "90 days" },
];

type GrantAccessDialogProps = ComputeDialogProps & {
	instance: ForkComputeInstance;
	/** Undefined while loading or after a failed load. */
	members: readonly OrganizationMemberWithUserData[] | undefined;
	membersError: unknown;
	onRetryMembers: () => void;
};

/** Grants one operation on an instance to one organization member. */
export const GrantAccessDialog: React.FC<GrantAccessDialogProps> = ({
	organizationId,
	instance,
	members,
	membersError,
	onRetryMembers,
	onClose,
	onCloseAutoFocus,
}) => {
	const queryClient = useQueryClient();
	const memberLabelId = useId();
	const grant = useMutation(
		updateComputeInventory(queryClient, organizationId),
	);
	const form = useFormik({
		initialValues: {
			consumer: "",
			operation: instance.operations[0] ?? "",
			scope: "",
			hours: "168",
		},
		validationSchema: Yup.object({
			consumer: Yup.string().required("Member is required."),
			operation: Yup.string().required("Operation is required."),
			scope: Yup.string()
				.trim()
				.required("Scope is required.")
				.max(512, "Scope can have up to 512 characters."),
			hours: Yup.string().required("Expiry is required."),
		}),
		onSubmit: ({ consumer, operation, scope, hours }) =>
			grant.mutate(
				{
					action: "grant",
					binding: {
						instance_id: instance.id,
						consumer,
						operation,
						scope: scope.trim(),
						expires_at: new Date(
							Date.now() + Number(hours) * 3_600_000,
						).toISOString(),
					},
				},
				{
					onSuccess: () => {
						toast.success("Access granted.");
						onClose();
					},
				},
			),
	});
	const getFieldHelpers = getFormHelpers(form);
	const memberField = getFieldHelpers("consumer");
	return (
		<FormDialog
			title={`Grant access to ${instance.name}`}
			description="Grant one operation to one member or service account until the access expires or is revoked."
			submitLabel="Grant access"
			isSubmitting={grant.isPending}
			error={grant.error}
			rejectedMessage="The server rejected this access. Check that the scope exists on this resource and supports the operation."
			onSubmit={form.handleSubmit}
			onClose={onClose}
			onCloseAutoFocus={onCloseAutoFocus}
		>
			{!members && Boolean(membersError) && (
				<Alert
					severity="error"
					actions={
						<Button
							type="button"
							variant="subtle"
							size="sm"
							onClick={onRetryMembers}
						>
							Retry
						</Button>
					}
				>
					<AlertDescription>
						{getErrorMessage(membersError, "Could not load members.")}
					</AlertDescription>
				</Alert>
			)}
			<FormField
				field={memberField}
				label={<span id={memberLabelId}>Member</span>}
				description="Only active members are listed. A new member becomes active after signing in."
				required
				control={(controlProps) => (
					<Autocomplete
						id={controlProps.id}
						triggerAriaLabelledBy={`${memberLabelId} ${controlProps.id}`}
						triggerAriaDescribedBy={controlProps["aria-describedby"]}
						value={
							members?.find(
								(member) => member.user_id === form.values.consumer,
							) ?? null
						}
						onChange={(member) =>
							form.setFieldValue("consumer", member?.user_id ?? "")
						}
						options={
							members?.filter((member) => member.status === "active") ?? []
						}
						getOptionValue={(member) => member.user_id}
						getOptionLabel={(member) => member.username}
						renderOption={(member) => (
							<AvatarData
								title={member.username}
								subtitle={
									member.is_service_account ? "Service account" : member.email
								}
								src={member.avatar_url}
							/>
						)}
						loading={!members && !membersError}
						placeholder="Select a member"
						noOptionsText="No active members found"
						disabled={grant.isPending}
					/>
				)}
			/>
			<SelectField
				field={getFieldHelpers("operation")}
				label="Operation"
				required
				disabled={grant.isPending}
				onValueChange={(operation) =>
					form.setFieldValue("operation", operation)
				}
			>
				{instance.operations.map((operation) => (
					<SelectItem key={operation} value={operation}>
						{operation}
					</SelectItem>
				))}
			</SelectField>
			<FormField
				field={getFieldHelpers("scope")}
				label="Scope"
				description={scopeHelp[form.values.operation]}
				autoComplete="off"
				required
				disabled={grant.isPending}
			/>
			<SelectField
				field={getFieldHelpers("hours")}
				label="Expires after"
				required
				disabled={grant.isPending}
				onValueChange={(hours) => form.setFieldValue("hours", hours)}
			>
				{expiryHours.map(({ value, label }) => (
					<SelectItem key={value} value={value}>
						{label}
					</SelectItem>
				))}
			</SelectField>
		</FormDialog>
	);
};
