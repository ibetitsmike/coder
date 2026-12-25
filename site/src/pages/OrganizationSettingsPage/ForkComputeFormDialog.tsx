import { isAxiosError } from "axios";
import * as Yup from "yup";
import { getErrorMessage } from "#/api/errors";
import { Alert, AlertDescription } from "#/components/Alert/Alert";
import { Button } from "#/components/Button/Button";
import {
	Dialog,
	DialogContent,
	DialogDescription,
	DialogFooter,
	DialogHeader,
	DialogTitle,
} from "#/components/Dialog/Dialog";
import { FormField } from "#/components/FormField/FormField";
import { Spinner } from "#/components/Spinner/Spinner";
import { Textarea } from "#/components/Textarea/Textarea";
import type { FormHelpers } from "#/utils/formUtils";

/** The compute API explains rejected requests as text, not as an API error. */
export const computeErrorMessage = (error: unknown, fallback: string) => {
	const status = isAxiosError(error) ? error.response?.status : undefined;
	if (status === 409) {
		return "The compute catalog changed. Review the inventory and retry.";
	}
	return status === 400 ? fallback : getErrorMessage(error, fallback);
};

/** Types without sample settings start from an empty object. */
export const formatSettings = (settings: object | undefined) =>
	JSON.stringify(settings ?? {}, null, 2);

const isJSONObject = (value: string | undefined) => {
	try {
		const parsed: unknown = JSON.parse(value ?? "");
		return (
			typeof parsed === "object" && parsed !== null && !Array.isArray(parsed)
		);
	} catch {
		return false;
	}
};

/** Matches the names that the server accepts. */
export const nameSchema = (label: string) =>
	Yup.string()
		.required(`${label} is required.`)
		.matches(
			/^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$/,
			"Start with a letter or number. Use up to 63 letters, numbers, dots, hyphens and underscores.",
		);

/** Adapters validate the contents on the server. */
export const settingsSchema = Yup.string().test(
	"json-object",
	"Enter a JSON object.",
	isJSONObject,
);

/**
 * These dialogs have no Radix trigger, so onCloseAutoFocus must restore focus.
 */
export type ComputeDialogProps = {
	organizationId: string;
	onClose: () => void;
	onCloseAutoFocus: (event: Event) => void;
};

type FormDialogProps = React.PropsWithChildren<
	Pick<ComputeDialogProps, "onClose" | "onCloseAutoFocus"> & {
		title: string;
		description: string;
		submitLabel: string;
		disabled?: boolean;
		isSubmitting: boolean;
		error: unknown;
		/** Explains a request that the server refused as invalid. */
		rejectedMessage: string;
		onSubmit: React.FormEventHandler<HTMLFormElement>;
	}
>;

// A long form scrolls, which would hide a new error below the fold.
const revealError = (element: HTMLDivElement | null) =>
	element?.scrollIntoView({ block: "nearest" });

/** Keeps the dialog open while a request is pending. */
export const FormDialog: React.FC<FormDialogProps> = ({
	title,
	description,
	submitLabel,
	disabled = false,
	isSubmitting,
	error,
	rejectedMessage,
	onSubmit,
	onClose,
	onCloseAutoFocus,
	children,
}) => (
	<Dialog
		open
		onOpenChange={(open) => {
			if (!open && !isSubmitting) {
				onClose();
			}
		}}
	>
		<DialogContent
			className="wrap-anywhere"
			onCloseAutoFocus={onCloseAutoFocus}
		>
			<DialogHeader>
				<DialogTitle>{title}</DialogTitle>
				<DialogDescription>{description}</DialogDescription>
			</DialogHeader>
			<form className="flex flex-col gap-4" onSubmit={onSubmit} noValidate>
				{children}
				{Boolean(error) && (
					<div ref={revealError}>
						<Alert severity="error">
							<AlertDescription>
								{computeErrorMessage(error, rejectedMessage)}
							</AlertDescription>
						</Alert>
					</div>
				)}
				<DialogFooter>
					<Button
						type="button"
						variant="outline"
						disabled={isSubmitting}
						onClick={onClose}
					>
						Cancel
					</Button>
					<Button type="submit" disabled={disabled || isSubmitting}>
						<Spinner loading={isSubmitting} />
						{submitLabel}
					</Button>
				</DialogFooter>
			</form>
		</DialogContent>
	</Dialog>
);

type SettingsFieldProps = { field: FormHelpers; disabled: boolean };

/** Edits adapter settings as JSON so that new types need no form changes. */
export const SettingsField: React.FC<SettingsFieldProps> = ({
	field,
	disabled,
}) => (
	<FormField
		field={field}
		label="Settings (JSON)"
		description="Never enter credentials here. Configure those on the server."
		required
		control={(controlProps) => (
			<Textarea
				{...controlProps}
				name={field.name}
				value={field.value}
				onChange={field.onChange}
				onBlur={field.onBlur}
				disabled={disabled}
				rows={7}
				spellCheck={false}
				className="font-mono"
			/>
		)}
	/>
);
