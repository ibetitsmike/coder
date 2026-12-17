// This file is fork code for the fork-staged-attachments experiment.

import {
	ClockIcon,
	FileIcon,
	type LucideIcon,
	RotateCcwIcon,
	TriangleAlertIcon,
} from "lucide-react";
import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import { getErrorMessage } from "#/api/errors";
import { retryForkChatStagedFile } from "#/api/forkStagedFiles";
import {
	type ForkChatStagedFilesList,
	forkChatStagedFiles,
	forkChatStagedFilesKey,
} from "#/api/queries/forkStagedFiles";
import type { ForkChatStagedFile } from "#/api/typesGenerated";
import { useStagedAttachmentsExperiment } from "../../hooks/useForkStagedFiles";
import {
	ComposerFileChip,
	ComposerFileChipAction,
} from "../ForkComposerFileChip";
import {
	type ForkStagedFileRetry,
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
	listFailed?: boolean;
	retries?: ReadonlyMap<string, ForkStagedFileRetry>;
	/** Retries the delivery of a failed file. Without it no retry shows. */
	onRetry?: (fileId: string) => void;
}> = ({ parts, files, listFailed, retries, onRetry }) => {
	const listState = files ? "loaded" : listFailed ? "error" : "loading";
	return (
		<>
			{getForkStagedMessageFileViews(parts, files, listState, retries).map(
				(view) =>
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
						>
							{view.canRetry && onRetry && (
								<ComposerFileChipAction
									aria-label={`Retry copying ${view.name}`}
									onClick={() => onRetry(view.id)}
								>
									<RotateCcwIcon className="size-3.5" />
								</ComposerFileChipAction>
							)}
						</ComposerFileChip>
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

type ForkStagedFileRetryTarget = { chatId: string; fileId: string };

/**
 * Retries the delivery of failed staged files of a chat. A retry stays in
 * flight until the chat's staged files list was fetched again, so the chip
 * goes from the retry to the new state of the file without showing the old
 * failure in between. A refused retry keeps the error of the server.
 * React Query gives a pending mutation the options of the latest render, so
 * a retry carries its chat and settles on that chat's list.
 */
export const useForkStagedFileRetries = (
	chatId: string,
): {
	retries: ReadonlyMap<string, ForkStagedFileRetry>;
	retry: (fileId: string) => void;
} => {
	const queryClient = useQueryClient();
	const [retries, setRetries] = useState<
		ReadonlyMap<string, ForkStagedFileRetry>
	>(new Map());
	const setRetry = (fileId: string, next: ForkStagedFileRetry | undefined) =>
		setRetries((current) => {
			const updated = new Map(current);
			if (next) {
				updated.set(fileId, next);
			} else {
				updated.delete(fileId);
			}
			return updated;
		});
	const retryMutation = useMutation({
		mutationFn: (target: ForkStagedFileRetryTarget) =>
			retryForkChatStagedFile(target.chatId, target.fileId),
		onMutate: ({ fileId }) => setRetry(fileId, { status: "pending" }),
		onSettled: async (retried, error, { chatId: retriedChatId, fileId }) => {
			const queryKey = forkChatStagedFilesKey(retriedChatId);
			try {
				await queryClient.cancelQueries({ queryKey });
				// The list may fail to load again, so the cache takes the retried
				// file first and cannot keep showing it as failed.
				if (retried) {
					queryClient.setQueryData<ForkChatStagedFilesList>(
						queryKey,
						(list) =>
							list && {
								...list,
								files: list.files.map((item) =>
									item.id === retried.id ? retried : item,
								),
							},
					);
				}
				await queryClient.invalidateQueries({ queryKey });
			} finally {
				setRetry(
					fileId,
					error
						? {
								status: "error",
								error: getErrorMessage(error, "The retry failed."),
							}
						: undefined,
				);
			}
		},
	});
	return {
		retries,
		retry: (fileId) => retryMutation.mutate({ chatId, fileId }),
	};
};

/**
 * The staged files of a sent message, with the delivery status that the
 * chat's staged files list gives. A failed file can be retried.
 */
export const ForkStagedMessageFiles: React.FC<ForkStagedMessageFilesState> = ({
	chatId,
	parts,
}) => {
	const { files, listState } = useForkStagedMessageFilesList(chatId);
	const { retries, retry } = useForkStagedFileRetries(chatId);
	return (
		<ForkStagedMessageFileChips
			parts={parts}
			files={files}
			listFailed={listState === "error"}
			retries={retries}
			onRetry={retry}
		/>
	);
};
