// This file is fork code for the fork-staged-attachments experiment.

import { ClockIcon, FileIcon, TriangleAlertIcon } from "lucide-react";
import { useQuery } from "react-query";
import { forkChatStagedFiles } from "#/api/queries/forkStagedFiles";
import type { ForkChatStagedFile } from "#/api/typesGenerated";
import { useStagedAttachmentsExperiment } from "../../hooks/useForkStagedFiles";
import { ComposerFileChip } from "../ForkComposerFileChip";
import type {
	ForkStagedMessageFilePart,
	ForkStagedMessageFilesState,
} from "./forkStagedMessageFiles";
import { WorkspaceFileChip } from "./WorkspaceFileChip";

type ChipStatus = {
	status: string;
	isError: boolean;
	isBusy: boolean;
	icon: typeof ClockIcon;
};

const chipStatus = (
	file: ForkChatStagedFile | undefined,
	listState: "loading" | "error" | "loaded",
): ChipStatus => {
	const waiting = { isError: false, isBusy: false, icon: ClockIcon };
	if (!file) {
		switch (listState) {
			case "loading":
				return { ...waiting, status: "Checking status", isBusy: true };
			case "error":
				return { ...waiting, status: "Status unavailable" };
			case "loaded":
				return { ...waiting, status: "No longer staged", icon: FileIcon };
		}
	}
	switch (file.state) {
		case "delivering":
			return { ...waiting, status: "Copying to the workspace", isBusy: true };
		case "failed":
			return {
				status: file.error || "Copying to the workspace failed",
				isError: true,
				isBusy: false,
				icon: TriangleAlertIcon,
			};
		default:
			return { ...waiting, status: "Waiting for a workspace" };
	}
};

/**
 * The chips of the staged files of a sent message. A file shows its
 * workspace path only once it is delivered; before that its chip shows
 * whether it waits, is being copied, or failed.
 */
export const ForkStagedMessageFileChips: React.FC<{
	parts: readonly ForkStagedMessageFilePart[];
	/** The chat's staged files by ID, once the list loaded. */
	files: ReadonlyMap<string, ForkChatStagedFile> | undefined;
	/** Whether the list could not load. */
	listFailed?: boolean;
}> = ({ parts, files, listFailed }) => {
	const listState = files ? "loaded" : listFailed ? "error" : "loading";
	return (
		<>
			{parts.map((part) => {
				const file = files?.get(part.file_id);
				const name = part.name || file?.name || "Staged file";
				if (file?.state === "delivered" && file.delivered_path) {
					return (
						<WorkspaceFileChip
							key={part.file_id}
							name={name}
							path={file.delivered_path}
							size={file.size_bytes}
						/>
					);
				}
				return (
					<ComposerFileChip
						key={part.file_id}
						name={name}
						{...chipStatus(file, listState)}
					/>
				);
			})}
		</>
	);
};

/**
 * The staged files of a sent message, with the delivery status that the
 * chat's staged files list gives. It shares that list with the composer,
 * which polls it while a file waits or is being copied.
 */
export const ForkStagedMessageFiles: React.FC<ForkStagedMessageFilesState> = ({
	chatId,
	parts,
}) => {
	const enabled = useStagedAttachmentsExperiment();
	const listQuery = useQuery({ ...forkChatStagedFiles(chatId), enabled });
	const files = listQuery.data
		? new Map(listQuery.data.files.map((file) => [file.id, file]))
		: undefined;
	return (
		<ForkStagedMessageFileChips
			parts={parts}
			files={files}
			listFailed={!enabled || listQuery.isError}
		/>
	);
};
