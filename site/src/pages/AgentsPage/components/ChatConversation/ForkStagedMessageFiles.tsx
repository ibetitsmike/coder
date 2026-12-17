// This file is fork code for the fork-staged-attachments experiment.

import {
	ClockIcon,
	FileIcon,
	type LucideIcon,
	TriangleAlertIcon,
} from "lucide-react";
import { useQuery } from "react-query";
import { forkChatStagedFiles } from "#/api/queries/forkStagedFiles";
import type { ForkChatStagedFile } from "#/api/typesGenerated";
import { useStagedAttachmentsExperiment } from "../../hooks/useForkStagedFiles";
import { ComposerFileChip } from "../ForkComposerFileChip";
import {
	type ForkStagedFilesListState,
	type ForkStagedMessageFilePart,
	type ForkStagedMessageFilesState,
	getForkStagedMessageFileViews,
} from "./forkStagedMessageFiles";
import { WorkspaceFileChip } from "./WorkspaceFileChip";

const toneIcons: Record<"waiting" | "busy" | "error" | "gone", LucideIcon> = {
	waiting: ClockIcon,
	busy: ClockIcon,
	error: TriangleAlertIcon,
	gone: FileIcon,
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
			{getForkStagedMessageFileViews(parts, files, listState).map((view) =>
				view.kind === "delivered" ? (
					<WorkspaceFileChip
						key={view.id}
						name={view.name}
						path={view.path}
						size={view.size}
					/>
				) : (
					<ComposerFileChip
						key={view.id}
						name={view.name}
						status={view.status}
						isError={view.tone === "error"}
						isBusy={view.tone === "busy"}
						icon={toneIcons[view.tone]}
					/>
				),
			)}
		</>
	);
};

/**
 * The chat's staged files by ID, for the bubbles of sent messages. While the
 * experiment is off it reads nothing, not even a list another reader left in
 * the cache. A bubble does not poll, and it does not refetch a list that
 * is already cached when it mounts: the composer's reader of the same list
 * polls it while a file waits or is being copied, so many bubbles add no
 * requests.
 */
export const useForkStagedMessageFilesList = (
	chatId: string,
): {
	files: ReadonlyMap<string, ForkChatStagedFile> | undefined;
	listState: ForkStagedFilesListState;
} => {
	const enabled = useStagedAttachmentsExperiment();
	const listQuery = useQuery({
		...forkChatStagedFiles(chatId),
		enabled,
		refetchInterval: false,
		refetchOnMount: false,
	});
	if (enabled && listQuery.data) {
		return {
			files: new Map(listQuery.data.files.map((file) => [file.id, file])),
			listState: "loaded",
		};
	}
	return {
		files: undefined,
		listState: !enabled || listQuery.isError ? "error" : "loading",
	};
};

/**
 * The staged files of a sent message, with the delivery status that the
 * chat's staged files list gives.
 */
export const ForkStagedMessageFiles: React.FC<ForkStagedMessageFilesState> = ({
	chatId,
	parts,
}) => {
	const { files, listState } = useForkStagedMessageFilesList(chatId);
	return (
		<ForkStagedMessageFileChips
			parts={parts}
			files={files}
			listFailed={listState === "error"}
		/>
	);
};
