// This file is fork code for the fork-staged-attachments experiment.

import { useContext, useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import {
	deleteForkChatStagedFile,
	uploadForkChatStagedFile,
} from "#/api/forkStagedFiles";
import {
	forkChatStagedFiles,
	forkChatStagedFilesKey,
} from "#/api/queries/forkStagedFiles";
import type { ForkChatStagedFile } from "#/api/typesGenerated";
import { toast } from "#/components/Toaster/toast";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { renameChatFileForUpload } from "../utils/chatAttachments";
import { formatAgentAttachmentUploadError } from "../utils/fileAttachmentLimits";

/** A composer chip of a file that is staged or on its way to be. */
export type ForkStagedFileEntry = {
	id: string;
	name: string;
	status: "uploading" | "staged" | "error";
	/** Fraction of the bytes sent while uploading, from 0 to 1. */
	progress?: number;
	error?: string;
};

type LocalUpload = {
	id: string;
	chatId: string;
	name: string;
	status: "uploading" | "error";
	progress: number;
	error?: string;
};

type UseForkStagedFilesReturn = {
	/** Whether the experiment is on and the hook serves the chat. */
	isActive: boolean;
	entries: readonly ForkStagedFileEntry[];
	/** The staged files the next message attaches. */
	sendableIds: readonly string[];
	isUploading: boolean;
	stage: (files: File[]) => void;
	remove: (id: string) => void;
	/** Hides the chips of files a message is sending. */
	markSent: (ids: readonly string[]) => void;
	/** Reloads the states the server holds, after a send settles. */
	refresh: () => void;
};

/**
 * Stages files that need a workspace while the chat has none it can use. The
 * server holds staged files, so a reload restores their chips from the list.
 * Uploads run one at a time, in the order the files arrived. The hook does
 * nothing while the fork-staged-attachments experiment is off.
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
	const controllersRef = useRef(new Map<string, AbortController>());
	const queueRef = useRef<Promise<void>>(Promise.resolve());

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
	const deleteMutation = useMutation({
		mutationFn: (args: { chatId: string; id: string }) =>
			deleteForkChatStagedFile(args.chatId, args.id),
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

	const runUpload = async (uploadChatId: string, id: string, file: File) => {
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
			queryClient.setQueryData<ForkChatStagedFile[]>(
				forkChatStagedFilesKey(uploadChatId),
				(old) => [...(old ?? []).filter((f) => f.id !== staged.id), staged],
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
		}
	};

	const stage = (files: File[]) => {
		if (!chatId || !active) {
			return;
		}
		const uploadChatId = chatId;
		for (const original of files) {
			const file = renameChatFileForUpload(original);
			const id = crypto.randomUUID();
			controllersRef.current.set(id, new AbortController());
			setLocalUploads((current) => [
				...current,
				{
					id,
					chatId: uploadChatId,
					name: file.name,
					status: "uploading",
					progress: 0,
				},
			]);
			queueRef.current = queueRef.current.then(() =>
				runUpload(uploadChatId, id, file),
			);
		}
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
		const key = forkChatStagedFilesKey(chatId);
		deleteMutation.mutate(
			{ chatId, id },
			{
				onSuccess: () =>
					queryClient.setQueryData<ForkChatStagedFile[]>(key, (old) =>
						old?.filter((file) => file.id !== id),
					),
				onError: (error) =>
					toast.error(formatAgentAttachmentUploadError(error)),
				onSettled: () => queryClient.invalidateQueries({ queryKey: key }),
			},
		);
	};

	const markSent = (ids: readonly string[]) => {
		if (!chatId || ids.length === 0) {
			return;
		}
		// The send moves them out of staged. A failed send leaves them
		// staged, and the refresh after it brings their chips back.
		queryClient.setQueryData<ForkChatStagedFile[]>(
			forkChatStagedFilesKey(chatId),
			(old) =>
				old?.map((file) =>
					ids.includes(file.id) && file.state === "staged"
						? { ...file, state: "pending" }
						: file,
				),
		);
	};

	const refresh = () => {
		if (chatId && active) {
			void queryClient.invalidateQueries({
				queryKey: forkChatStagedFilesKey(chatId),
			});
		}
	};

	const staged = active
		? (listQuery.data ?? []).filter((file) => file.state === "staged")
		: [];
	const local = active
		? localUploads.filter((upload) => upload.chatId === chatId)
		: [];
	const entries: ForkStagedFileEntry[] = [
		...staged.map((file) => ({
			id: file.id,
			name: file.name,
			status: "staged" as const,
		})),
		...local.map(({ id, name, status, progress, error }) => ({
			id,
			name,
			status,
			progress,
			error,
		})),
	];
	return {
		isActive: active,
		entries,
		sendableIds: staged.map((file) => file.id),
		isUploading: local.some((upload) => upload.status === "uploading"),
		stage,
		remove,
		markSent,
		refresh,
	};
}
