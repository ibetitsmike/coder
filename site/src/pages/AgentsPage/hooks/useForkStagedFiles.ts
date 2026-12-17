// This file is fork code for the fork-staged-attachments experiment.

import { useContext, useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import { getErrorMessage, isApiError } from "#/api/errors";
import {
	cancelForkChatStagedFileUpload,
	deleteForkChatStagedFile,
	uploadForkChatStagedFile,
} from "#/api/forkStagedFiles";
import {
	forkChatStagedFiles,
	forkChatStagedFilesKey,
	nextForkStagedFilesSeq,
} from "#/api/queries/forkStagedFiles";
import type {
	ChatForkStagedFilePart,
	ChatMessagePart,
	ForkChatStagedFile,
} from "#/api/typesGenerated";
import { toast } from "#/components/Toaster/toast";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { generateUUID } from "#/utils/random";
import type { ForkStagedFilesProps } from "../components/ForkStagedFilePreview";
import { renameChatFileForUpload } from "../utils/chatAttachments";
import { formatAgentAttachmentUploadError } from "../utils/fileAttachmentLimits";

/** A composer chip of a file that is staged or on its way to be. */
export type ForkStagedFileEntry = {
	id: string;
	name: string;
	/** An "error" entry is an upload that failed and can be retried. */
	status: "uploading" | "staged" | "error";
	/** Fraction of the bytes sent while uploading, from 0 to 1. */
	progress?: number;
	error?: string;
};

type LocalUpload = {
	/** Also the upload ID the server stores, so a retry stays one file. */
	id: string;
	chatId: string;
	file: File;
	status: "uploading" | "error";
	progress: number;
	error?: string;
};

// A change that a list requested before it does not show yet. seq is unset
// while the request runs, and set from nextForkStagedFilesSeq once it ends.
type ListChange = { seq?: number };

type UseForkStagedFilesReturn = {
	/** Whether the experiment is on and the hook serves the chat. */
	isActive: boolean;
	entries: readonly ForkStagedFileEntry[];
	/** The staged files the next message attaches. */
	sendableIds: readonly string[];
	/** Why the list of staged files could not load, if it failed. */
	listError: string | undefined;
	reloadList: () => void;
	/** Whether the first list is still loading, so the staged files are unknown. */
	isLoadingList: boolean;
	isUploading: boolean;
	stage: (files: File[]) => void;
	/** Uploads a failed file again. */
	retry: (id: string) => void;
	remove: (id: string) => void;
	/** Holds back the files a send attaches and returns their IDs. */
	beginSend: () => readonly string[];
	/**
	 * Ends a send or an edit, whatever its outcome. Its files stay held back
	 * until a list requested after it, so a failed send restores only the
	 * files the server still holds as staged. The new list also shows the
	 * files that an edit returned to staging.
	 */
	endSend: (ids: readonly string[]) => void;
};

/**
 * Whether the fork-staged-attachments experiment is on. Upstream stories and
 * tests mount the chat page without a dashboard, so a missing one counts as
 * the experiment off.
 */
export const useStagedAttachmentsExperiment = (): boolean =>
	useContext(DashboardContext)?.experiments.includes(
		"fork-staged-attachments",
	) ?? false;

/**
 * Stages files that need a workspace while the chat has none it can use. The
 * server holds staged files, so a reload restores their chips from the list.
 * Uploads run one at a time, in the order the files arrived. The hook does
 * nothing while the fork-staged-attachments experiment is off.
 *
 * A list requested before an upload, a send or a removal ended can land after
 * it. The hook keeps its own view of each such change until a list requested
 * after it, so a late list neither drops a new file nor restores a sent one.
 */
export function useForkStagedFiles(
	chatId: string | undefined,
	enabled: boolean,
): UseForkStagedFilesReturn {
	const queryClient = useQueryClient();
	const experimentEnabled = useStagedAttachmentsExperiment();
	const active = experimentEnabled && enabled && chatId !== undefined;
	// The list loads and polls during an edit too, because this is the only
	// reader that polls it: the bubbles of sent messages read it unpolled.
	const listQuery = useQuery({
		...forkChatStagedFiles(chatId ?? ""),
		enabled: experimentEnabled && chatId !== undefined,
	});
	const [localUploads, setLocalUploads] = useState<readonly LocalUpload[]>([]);
	// Rows that uploads returned. Keyed by file ID, which no other chat shares.
	const [uploaded, setUploaded] = useState<
		ReadonlyMap<string, ListChange & { file: ForkChatStagedFile }>
	>(new Map());
	// Rows that a send or a removal holds back, by file ID or upload ID.
	const [withheld, setWithheld] = useState<ReadonlyMap<string, ListChange>>(
		new Map(),
	);
	const controllersRef = useRef(new Map<string, AbortController>());
	const queueRef = useRef<Promise<void>>(Promise.resolve());

	// Requests a list that shows every change that ended before the call.
	// invalidateQueries alone reuses a first fetch in flight, which can
	// predate the change, so the fetch in flight is canceled first.
	const refetchList = (listChatId: string) => {
		const queryKey = forkChatStagedFilesKey(listChatId);
		void queryClient
			.cancelQueries({ queryKey })
			.then(() => queryClient.invalidateQueries({ queryKey }));
	};
	const changeWithheld = (
		ids: readonly string[],
		change: (next: Map<string, ListChange>, id: string) => void,
	) =>
		setWithheld((current) => {
			const next = new Map(current);
			for (const id of ids) {
				change(next, id);
			}
			return next;
		});
	const withhold = (ids: readonly string[]) =>
		changeWithheld(ids, (next, id) => next.set(id, {}));
	const settleWithheld = (ids: readonly string[]) => {
		const seq = nextForkStagedFilesSeq();
		changeWithheld(ids, (next, id) => {
			if (next.has(id)) {
				next.set(id, { seq });
			}
		});
	};
	const releaseWithheld = (ids: readonly string[]) =>
		changeWithheld(ids, (next, id) => next.delete(id));

	const uploadMutation = useMutation({
		mutationFn: (args: {
			chatId: string;
			uploadId: string;
			file: File;
			signal: AbortSignal;
			onProgress: (fraction: number) => void;
		}) =>
			uploadForkChatStagedFile(args.chatId, args.file, {
				uploadId: args.uploadId,
				signal: args.signal,
				onProgress: args.onProgress,
			}),
	});
	// The callbacks sit on the mutation, not on mutate, so each of several
	// removals in flight runs them, even after the composer unmounts.
	const deleteMutation = useMutation({
		mutationFn: (args: { chatId: string; id: string }) =>
			deleteForkChatStagedFile(args.chatId, args.id),
		onSuccess: (_, { id }) => settleWithheld([id]),
		onError: (error, { id }) => {
			if (isApiError(error) && error.response.status === 404) {
				settleWithheld([id]);
				return;
			}
			releaseWithheld([id]);
			toast.error(formatAgentAttachmentUploadError(error));
		},
		onSettled: (_, __, { chatId }) => refetchList(chatId),
	});
	// Canceling the upload by its ID also refuses a request of it that the
	// server has not seen yet, so a removed file cannot come back staged.
	const cancelMutation = useMutation({
		mutationFn: (args: { chatId: string; uploadId: string }) =>
			cancelForkChatStagedFileUpload(args.chatId, args.uploadId),
		onSuccess: (_, { uploadId }) => settleWithheld([uploadId]),
		onError: (error, { uploadId }) => {
			releaseWithheld([uploadId]);
			toast.error(formatAgentAttachmentUploadError(error));
		},
		onSettled: (_, __, { chatId }) => refetchList(chatId),
	});

	// Leaving the chat cancels its uploads in flight and drops their chips.
	useEffect(() => {
		const controllers = controllersRef.current;
		return () => {
			for (const controller of controllers.values()) {
				controller.abort();
			}
			controllers.clear();
			setLocalUploads([]);
		};
	}, [chatId]);

	const updateLocal = (id: string, update: Partial<LocalUpload>) =>
		setLocalUploads((current) =>
			current.map((upload) =>
				upload.id === id ? { ...upload, ...update } : upload,
			),
		);
	const dropLocal = (id: string) =>
		setLocalUploads((current) => current.filter((upload) => upload.id !== id));
	const abortLocal = (id: string) => {
		controllersRef.current.get(id)?.abort();
		controllersRef.current.delete(id);
		dropLocal(id);
	};

	const runUpload = async ({ id, chatId: uploadChatId, file }: LocalUpload) => {
		const controller = controllersRef.current.get(id);
		if (!controller || controller.signal.aborted) {
			return;
		}
		try {
			const staged = await uploadMutation.mutateAsync({
				chatId: uploadChatId,
				uploadId: id,
				file,
				signal: controller.signal,
				onProgress: (progress) => updateLocal(id, { progress }),
			});
			// A removal canceled the upload by its ID, so the stored row only
			// waits for the server to drop it.
			if (controller.signal.aborted) {
				return;
			}
			const seq = nextForkStagedFilesSeq();
			setUploaded((current) =>
				new Map(current).set(staged.id, { file: staged, seq }),
			);
			dropLocal(id);
		} catch (error: unknown) {
			if (!controller.signal.aborted) {
				updateLocal(id, {
					status: "error",
					error: formatAgentAttachmentUploadError(error),
				});
			}
		} finally {
			controllersRef.current.delete(id);
			// A failed upload can still have stored the file if only the
			// response was lost. The new list shows the file with this upload's
			// ID, and that row takes the place of the failed chip.
			refetchList(uploadChatId);
		}
	};

	const enqueue = (upload: LocalUpload) => {
		controllersRef.current.set(upload.id, new AbortController());
		queueRef.current = queueRef.current.then(() => runUpload(upload));
	};

	const stage = (files: File[]) => {
		if (!chatId || !active) {
			return;
		}
		const uploads = files.map(
			(original): LocalUpload => ({
				id: generateUUID(),
				chatId,
				file: renameChatFileForUpload(original),
				status: "uploading",
				progress: 0,
			}),
		);
		setLocalUploads((current) => [...current, ...uploads]);
		for (const upload of uploads) {
			enqueue(upload);
		}
	};

	const retry = (id: string) => {
		const upload = localUploads.find(
			(local) => local.id === id && local.status === "error",
		);
		if (!upload || !active || upload.chatId !== chatId) {
			return;
		}
		updateLocal(id, { status: "uploading", progress: 0, error: undefined });
		enqueue({ ...upload, status: "uploading", progress: 0 });
	};

	const list = active ? listQuery.data : undefined;
	const listShows = (change: ListChange) =>
		change.seq !== undefined &&
		list !== undefined &&
		list.requestSeq > change.seq;
	const rows = new Map<string, ForkChatStagedFile>();
	for (const file of list?.files ?? []) {
		rows.set(file.id, file);
	}
	for (const [id, change] of uploaded) {
		if (active && change.file.chat_id === chatId && !listShows(change)) {
			rows.set(id, change.file);
		}
	}
	const staged = [...rows.values()].filter((file) => {
		// A send holds a file by its ID and a removal by its upload ID. A hold
		// that a later list showed does not cancel a newer one.
		const holds = [
			withheld.get(file.id),
			file.upload_id ? withheld.get(file.upload_id) : undefined,
		];
		return (
			file.state === "staged" &&
			holds.every((change) => change === undefined || listShows(change))
		);
	});
	// A row that the server stored for an upload stands for it, so a lost
	// response leaves one chip, not the row and a failed upload.
	const storedUploads = new Set<string>();
	for (const file of rows.values()) {
		if (file.upload_id && file.state !== "uploading") {
			storedUploads.add(file.upload_id);
		}
	}
	const local = active
		? localUploads.filter(
				(upload) => upload.chatId === chatId && !storedUploads.has(upload.id),
			)
		: [];

	const remove = (id: string) => {
		const upload = localUploads.find((entry) => entry.id === id);
		if (upload || controllersRef.current.has(id)) {
			abortLocal(id);
			const uploadChatId = upload?.chatId ?? chatId;
			if (uploadChatId) {
				withhold([id]);
				cancelMutation.mutate({ chatId: uploadChatId, uploadId: id });
			}
			return;
		}
		if (!chatId) {
			return;
		}
		const uploadId = rows.get(id)?.upload_id;
		if (uploadId) {
			// A retry of the upload can still reach the server and store the
			// file again, so the upload is canceled by its ID.
			abortLocal(uploadId);
			withhold([uploadId]);
			cancelMutation.mutate({ chatId, uploadId });
			return;
		}
		withhold([id]);
		deleteMutation.mutate({ chatId, id });
	};
	const sendableIds = staged.map((file) => file.id);

	const beginSend = () => {
		for (const file of staged) {
			if (file.upload_id) {
				dropLocal(file.upload_id);
			}
		}
		withhold(sendableIds);
		return sendableIds;
	};
	const endSend = (ids: readonly string[]) => {
		if (!chatId) {
			return;
		}
		if (ids.length > 0) {
			settleWithheld(ids);
		}
		refetchList(chatId);
	};

	const entries: ForkStagedFileEntry[] = [
		...staged.map((file) => ({
			id: file.id,
			name: file.name,
			status: "staged" as const,
		})),
		...local.map(({ id, file, status, progress, error }) => ({
			id,
			name: file.name,
			status,
			progress,
			error,
		})),
	];
	return {
		isActive: active,
		entries,
		sendableIds,
		listError:
			active && listQuery.isError
				? getErrorMessage(listQuery.error, "Could not load staged files.")
				: undefined,
		reloadList: () => {
			if (chatId && active) {
				refetchList(chatId);
			}
		},
		isLoadingList: active && listQuery.isPending,
		isUploading: local.some((upload) => upload.status === "uploading"),
		stage,
		retry,
		remove,
		beginSend,
		endSend,
	};
}

type StagedFilePart = ChatForkStagedFilePart & { file_id: string };

/**
 * The staged files that a queued or sent message holds while the composer
 * edits it.
 * The edit keeps each file unless the user removes its chip. The server
 * deletes a removed file once the edit is saved, so it never returns to the
 * composer.
 * A new blocks array starts a new edit, so it forgets the removals.
 * While the experiment is off it returns no files, and the server refuses to
 * save new content for a message that holds staged files.
 */
export function useForkEditStagedFiles(
	blocks: readonly ChatMessagePart[],
	enabled: boolean,
): {
	/** The staged files the edited message keeps. */
	ids: readonly string[];
	/** Unset while the experiment is off or no message is edited. */
	props: ForkStagedFilesProps | undefined;
} {
	const experimentEnabled = useStagedAttachmentsExperiment();
	const [removed, setRemoved] = useState<{
		blocks: readonly ChatMessagePart[];
		ids: readonly string[];
	} | null>(null);
	if (!experimentEnabled || !enabled) {
		return { ids: [], props: undefined };
	}
	const removedIds = removed?.blocks === blocks ? removed.ids : [];
	const kept = blocks.filter(
		(block): block is StagedFilePart =>
			block.type === "fork-staged-file" &&
			block.file_id !== undefined &&
			block.file_id !== "" &&
			!removedIds.includes(block.file_id),
	);
	return {
		ids: kept.map((part) => part.file_id),
		props: {
			entries: kept.map((part) => ({
				id: part.file_id,
				name: part.name || "Staged file",
				status: "staged",
			})),
			// A staged chip offers no retry.
			onRetry: () => {},
			onRemove: (id) => setRemoved({ blocks, ids: [...removedIds, id] }),
		},
	};
}
