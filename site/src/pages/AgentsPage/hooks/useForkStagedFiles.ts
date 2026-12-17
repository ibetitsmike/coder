// This file is fork code for the fork-staged-attachments experiment.

import { useContext, useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import { getErrorMessage, isApiError } from "#/api/errors";
import {
	deleteForkChatStagedFile,
	uploadForkChatStagedFile,
} from "#/api/forkStagedFiles";
import {
	forkChatStagedFiles,
	forkChatStagedFilesKey,
	nextForkStagedFilesSeq,
} from "#/api/queries/forkStagedFiles";
import type { ForkChatStagedFile } from "#/api/typesGenerated";
import { toast } from "#/components/Toaster/toast";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { generateUUID } from "#/utils/random";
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
	/** Requests the list again. */
	reloadList: () => void;
	isUploading: boolean;
	stage: (files: File[]) => void;
	/** Uploads a failed file again. */
	retry: (id: string) => void;
	remove: (id: string) => void;
	/** Holds back the files a send attaches and returns their IDs. */
	beginSend: () => readonly string[];
	/**
	 * Ends a send, whatever its outcome. Its files stay held back until a
	 * list requested after it, so a failed send restores only the files the
	 * server still holds as staged.
	 */
	endSend: (ids: readonly string[]) => void;
};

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
	// Upstream stories and tests mount the chat page without a dashboard, so
	// a missing one counts as the experiment off.
	const experimentEnabled =
		useContext(DashboardContext)?.experiments.includes(
			"fork-staged-attachments",
		) ?? false;
	const active = experimentEnabled && enabled && chatId !== undefined;
	const listQuery = useQuery({
		...forkChatStagedFiles(chatId ?? ""),
		enabled: active,
	});
	const [localUploads, setLocalUploads] = useState<readonly LocalUpload[]>([]);
	// Rows that uploads returned. Keyed by file ID, which no other chat shares.
	const [uploaded, setUploaded] = useState<
		ReadonlyMap<string, ListChange & { file: ForkChatStagedFile }>
	>(new Map());
	// Rows that a send or a removal holds back.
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
			file: File;
			signal: AbortSignal;
			onProgress: (fraction: number) => void;
		}) =>
			uploadForkChatStagedFile(args.chatId, args.file, {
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

	const runUpload = async ({ id, chatId: uploadChatId, file }: LocalUpload) => {
		const controller = controllersRef.current.get(id);
		if (!controller || controller.signal.aborted) {
			return;
		}
		try {
			const staged = await uploadMutation.mutateAsync({
				chatId: uploadChatId,
				file,
				signal: controller.signal,
				onProgress: (progress) => updateLocal(id, { progress }),
			});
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
			// A failed or canceled upload can still have stored the file if
			// only the response was lost. The new list shows such a file as
			// its own chip, so the user sees it and can remove it.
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

	const remove = (id: string) => {
		const controller = controllersRef.current.get(id);
		if (controller || localUploads.some((upload) => upload.id === id)) {
			controller?.abort();
			controllersRef.current.delete(id);
			dropLocal(id);
			return;
		}
		if (!chatId) {
			return;
		}
		withhold([id]);
		deleteMutation.mutate({ chatId, id });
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
		const change = withheld.get(file.id);
		return (
			file.state === "staged" && (change === undefined || listShows(change))
		);
	});
	const local = active
		? localUploads.filter((upload) => upload.chatId === chatId)
		: [];
	const sendableIds = staged.map((file) => file.id);

	const beginSend = () => {
		withhold(sendableIds);
		return sendableIds;
	};
	const endSend = (ids: readonly string[]) => {
		if (ids.length === 0 || !chatId) {
			return;
		}
		settleWithheld(ids);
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
		isUploading: local.some((upload) => upload.status === "uploading"),
		stage,
		retry,
		remove,
		beginSend,
		endSend,
	};
}
