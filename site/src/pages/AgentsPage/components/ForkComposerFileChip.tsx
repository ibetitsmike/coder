// This file is fork code: the composer chip that workspace uploads and
// fork-staged-attachments files share.

import { cn } from "cn";
import type { LucideIcon } from "lucide-react";
import { Button, type ButtonProps } from "#/components/Button/Button";
import { Spinner } from "#/components/Spinner/Spinner";

type ComposerFileChipProps = {
	name: string;
	status: string;
	/** Shows the status as an error. */
	isError: boolean;
	/** Shows a spinner in place of the icon. */
	isBusy: boolean;
	icon: LucideIcon;
	/** Buttons after the name, such as a remove button. */
	children?: React.ReactNode;
};

/** A composer chip of a file on its way to the chat: its name and status. */
export const ComposerFileChip: React.FC<ComposerFileChipProps> = ({
	name,
	status,
	isError,
	isBusy,
	icon: Icon,
	children,
}) => (
	<div className="flex max-w-64 items-center gap-2 rounded-md border bg-surface-tertiary px-2.5 py-1.5 text-xs">
		{isBusy ? (
			<Spinner className="size-3.5 shrink-0 text-content-secondary" loading />
		) : (
			<Icon
				aria-hidden="true"
				className="size-3.5 shrink-0 text-content-secondary"
			/>
		)}
		<div className="min-w-0 flex-1">
			<div className="truncate font-medium text-content-primary">{name}</div>
			<div
				className={cn(
					"truncate text-2xs",
					isError ? "text-content-destructive" : "text-content-secondary",
				)}
			>
				{status}
			</div>
		</div>
		{children}
	</div>
);

/** An icon button on a composer file chip. Its aria-label names the action. */
export const ComposerFileChipAction: React.FC<
	Omit<ButtonProps, "type" | "variant" | "size">
> = ({ className, ...props }) => (
	<Button
		type="button"
		variant="subtle"
		size="icon"
		className={cn(
			"size-5 shrink-0 text-content-secondary hover:text-content-primary",
			className,
		)}
		{...props}
	/>
);
