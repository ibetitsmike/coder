import { HardDriveUploadIcon, XIcon } from "lucide-react";
import prettyBytes from "pretty-bytes";
import {
	Tooltip,
	TooltipContent,
	TooltipTrigger,
} from "#/components/Tooltip/Tooltip";
import {
	isWorkspaceUploadInProgress,
	type WorkspaceFileUpload,
} from "../hooks/useWorkspaceFileUploads";
import {
	ComposerFileChip,
	ComposerFileChipAction,
} from "./ForkComposerFileChip";

const uploadStatusLabel = (upload: WorkspaceFileUpload): string => {
	switch (upload.status) {
		case "deferred":
			return "Uploads when sent";
		case "queued":
			return "Waiting to upload...";
		case "uploading":
			return "Uploading to workspace...";
		case "uploaded":
			return upload.response
				? `${prettyBytes(upload.response.size)} in workspace`
				: "In workspace";
		case "error":
			return upload.error ?? "Upload failed";
	}
};

/**
 * Composer chip strip for files streamed into the chat's workspace
 * filesystem. Uploads are eager, so removing a chip only detaches the
 * reference from the draft message; bytes already written stay in the
 * workspace.
 */
export const WorkspaceUploadPreview: React.FC<{
	uploads: readonly WorkspaceFileUpload[];
	onRemove: (id: string) => void;
}> = ({ uploads, onRemove }) => {
	if (uploads.length === 0) {
		return null;
	}
	return (
		<div className="flex flex-wrap gap-2 px-3 pt-3">
			{uploads.map((upload) => {
				const name = upload.response?.name ?? upload.file.name;
				return (
					<ComposerFileChip
						key={upload.id}
						name={name}
						status={uploadStatusLabel(upload)}
						isError={upload.status === "error"}
						isBusy={upload.status === "uploading"}
						icon={HardDriveUploadIcon}
					>
						<Tooltip>
							<TooltipTrigger asChild>
								<ComposerFileChipAction
									aria-label={`Remove ${name}`}
									onClick={() => onRemove(upload.id)}
								>
									<XIcon className="size-3.5" />
								</ComposerFileChipAction>
							</TooltipTrigger>
							<TooltipContent side="top">
								{upload.status === "uploaded"
									? "Removes the reference. Uploaded bytes stay in the workspace."
									: isWorkspaceUploadInProgress(upload)
										? "Cancel this upload"
										: "Remove this file"}
							</TooltipContent>
						</Tooltip>
					</ComposerFileChip>
				);
			})}
		</div>
	);
};
