// This file is fork code for the fork-staged-attachments experiment.

import { cn } from "cn";
import { ClockIcon, RotateCcwIcon, XIcon } from "lucide-react";
import { MaxChatFileSizeBytes } from "#/api/typesGenerated";
import { Button } from "#/components/Button/Button";
import { Spinner } from "#/components/Spinner/Spinner";
import type { ForkStagedFileEntry } from "../hooks/useForkStagedFiles";
import {
	isRasterImageMediaType,
	shouldRouteFileToWorkspace,
} from "../utils/chatAttachments";

/**
 * The staged files of a chat, for the composer. The composer gets them only
 * while the fork-staged-attachments experiment serves the chat, and then
 * sends every file it cannot take inline to the workspace or to staging.
 */
export type ForkStagedFilesProps = {
	entries: readonly ForkStagedFileEntry[];
	// Why the staged files of the chat could not load, if they did not.
	listError?: string;
	onReload?: () => void;
	// Present only while the chat has no workspace that takes uploads.
	onStage?: (files: File[]) => void;
	onRetry: (id: string) => void;
	onRemove: (id: string) => void;
};

/**
 * Returns true for a file the chat cannot take inline: a type off the
 * attachment allowlist, or one over the inline size limit that the composer
 * cannot shrink. Raster images are resized, so they stay inline.
 */
export const shouldForkStageFile = (file: File): boolean =>
	shouldRouteFileToWorkspace(file) ||
	(file.size > MaxChatFileSizeBytes && !isRasterImageMediaType(file.type));

const statusLabel = (entry: ForkStagedFileEntry): string => {
	switch (entry.status) {
		case "uploading":
			return `Staging ${Math.round((entry.progress ?? 0) * 100)}%`;
		case "staged":
			return "Copied to the workspace once the chat has one";
		case "error":
			return entry.error ?? "Staging failed";
	}
};

/** Composer chips for files staged until the chat has a workspace. */
export const ForkStagedFilePreview: React.FC<ForkStagedFilesProps> = ({
	entries,
	listError,
	onReload,
	onRetry,
	onRemove,
}) => {
	if (entries.length === 0 && !listError) {
		return null;
	}
	return (
		<div className="flex flex-wrap gap-2 px-3 pt-3">
			{listError && (
				<div
					role="alert"
					className="flex w-full items-center gap-2 text-xs text-content-destructive"
				>
					<span className="min-w-0 flex-1 truncate">
						Staged files could not load: {listError}
					</span>
					{onReload && (
						<Button type="button" variant="subtle" size="sm" onClick={onReload}>
							Reload staged files
						</Button>
					)}
				</div>
			)}
			{entries.map((entry) => (
				<div
					key={entry.id}
					className="flex max-w-64 items-center gap-2 rounded-md border bg-surface-tertiary px-2.5 py-1.5 text-xs"
				>
					{entry.status === "uploading" ? (
						<Spinner
							className="size-3.5 shrink-0 text-content-secondary"
							loading
						/>
					) : (
						<ClockIcon
							aria-hidden="true"
							className="size-3.5 shrink-0 text-content-secondary"
						/>
					)}
					<div className="min-w-0 flex-1">
						<div className="truncate font-medium text-content-primary">
							{entry.name}
						</div>
						<div
							className={cn(
								"truncate text-2xs",
								entry.status === "error"
									? "text-content-destructive"
									: "text-content-secondary",
							)}
						>
							{statusLabel(entry)}
						</div>
					</div>
					{entry.status === "error" && (
						<Button
							type="button"
							variant="subtle"
							size="icon"
							className="size-5 shrink-0 text-content-secondary hover:text-content-primary"
							aria-label={`Retry ${entry.name}`}
							onClick={() => onRetry(entry.id)}
						>
							<RotateCcwIcon className="size-3.5" />
						</Button>
					)}
					<Button
						type="button"
						variant="subtle"
						size="icon"
						className="size-5 shrink-0 text-content-secondary hover:text-content-primary"
						aria-label={`Remove ${entry.name}`}
						onClick={() => onRemove(entry.id)}
					>
						<XIcon className="size-3.5" />
					</Button>
				</div>
			))}
		</div>
	);
};
