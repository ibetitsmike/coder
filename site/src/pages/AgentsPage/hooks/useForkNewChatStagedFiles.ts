// This file is fork code for the fork-staged-attachments experiment.

import { useRef, useState } from "react";
import { useMutation } from "react-query";
import { isApiError } from "#/api/errors";
import {
	cancelForkChatStagedFileUpload,
	uploadForkChatStagedFile,
} from "#/api/forkStagedFiles";
import { toast } from "#/components/Toaster/toast";
import { generateUUID } from "#/utils/random";
import type { ForkStagedFilesProps } from "../components/ForkStagedFilePreview";
import { renameChatFileForUpload } from "../utils/chatAttachments";
import { formatAgentAttachmentUploadError } from "../utils/fileAttachmentLimits";
import {
	type ForkStagedFileEntry,
	useStagedAttachmentsExperiment,
} from "./useForkStagedFiles";

type QueuedFile = {
	id: string;
	file: File;
	status: ForkStagedFileEntry["status"];
	progress: number;
	error?: string;
};

type Upload = {
	chatId: string;
	uploadId: string;
	controller: AbortController;
	stagedId?: string;
	canceled?: boolean;
};

/** The staging of the queued files for one submit of the new chat page. */
export type ForkNewChatStaging = {
	/** Stages the queued files for the new chat. Throws on a refused file. */
	stage: (chatId: string) => Promise<void>;
	/**
	 * Returns the IDs of the staged files that were not removed, and keeps
	 * them from removal until discard or reset, as the message takes them.
	 */
	commit: () => readonly string[];
	/**
	 * Cancels every upload of the submit, so that no staged file outlives a
	 * chat that the page archives. The server keeps a file that a sent
	 * message holds.
	 */
	discard: () => Promise<void>;
};

/**
 * Queues the files that need a workspace on the new chat page, where no chat
 * exists yet to stage them for. The submit creates the chat, stages every
 * queued file for it, and sends the IDs that commit returns with the first
 * message. A failed submit discards its uploads and keeps every file, so the
 * next submit stages them again for the chat it creates. Returns no props
 * while the experiment is off.
 */
export function useForkNewChatStagedFiles(canStage: boolean): {
	props: ForkStagedFilesProps | undefined;
	count: number;
	staging: ForkNewChatStaging;
	reset: () => void;
} {
	const enabled = useStagedAttachmentsExperiment();
	const [queued, setQueued] = useState<readonly QueuedFile[]>([]);
	const [committed, setCommitted] = useState(false);
	const committedRef = useRef(false);
	// The uploads of the current submit by queue entry, kept after they
	// finish so that a later removal or a failed submit can cancel them.
	const uploadsRef = useRef(new Map<string, Upload>());
	const removedRef = useRef(new Set<string>());

	const uploadMutation = useMutation({
		mutationFn: (args: {
			chatId: string;
			file: File;
			upload: Upload;
			onProgress: (fraction: number) => void;
		}) =>
			uploadForkChatStagedFile(args.chatId, args.file, {
				uploadId: args.upload.uploadId,
				signal: args.upload.controller.signal,
				onProgress: args.onProgress,
			}),
	});
	const cancelMutation = useMutation({
		mutationFn: (upload: Upload) =>
			cancelForkChatStagedFileUpload(upload.chatId, upload.uploadId),
		onError: (error) => {
			if (!isApiError(error) || error.response.status !== 409) {
				toast.error(formatAgentAttachmentUploadError(error));
			}
		},
	});

	const update = (id: string, change: Partial<QueuedFile>) =>
		setQueued((current) =>
			current.map((entry) =>
				entry.id === id ? { ...entry, ...change } : entry,
			),
		);

	const setLocked = (locked: boolean) => {
		committedRef.current = locked;
		setCommitted(locked);
	};

	const cancel = (upload: Upload) => {
		upload.canceled = true;
		upload.controller.abort();
		return cancelMutation.mutateAsync(upload);
	};

	const uploadOne = async (chatId: string, entry: QueuedFile) => {
		const upload: Upload = {
			chatId,
			uploadId: generateUUID(),
			controller: new AbortController(),
		};
		uploadsRef.current.set(entry.id, upload);
		update(entry.id, { status: "uploading", progress: 0, error: undefined });
		try {
			const staged = await uploadMutation.mutateAsync({
				chatId,
				file: entry.file,
				upload,
				onProgress: (progress) => update(entry.id, { progress }),
			});
			upload.stagedId = staged.id;
			update(entry.id, { status: "staged" });
		} catch (error) {
			if (upload.canceled) {
				return;
			}
			update(entry.id, {
				status: "error",
				error: formatAgentAttachmentUploadError(error),
			});
			throw error;
		}
	};

	const stage = async (chatId: string) => {
		uploadsRef.current = new Map();
		for (const entry of queued) {
			if (!removedRef.current.has(entry.id)) {
				await uploadOne(chatId, entry);
			}
		}
	};

	const commit = () => {
		setLocked(true);
		const ids: string[] = [];
		for (const upload of uploadsRef.current.values()) {
			if (!upload.canceled && upload.stagedId !== undefined) {
				ids.push(upload.stagedId);
			}
		}
		return ids;
	};

	const discard = async () => {
		const uploads = [...uploadsRef.current.values()].filter(
			(upload) => !upload.canceled,
		);
		uploadsRef.current = new Map();
		await Promise.allSettled(uploads.map(cancel));
		setLocked(false);
	};

	// A removal during the submit cancels the upload by its ID, also after
	// its file was stored, so its file never joins the first message.
	const remove = (id: string) => {
		if (committedRef.current) {
			return;
		}
		removedRef.current.add(id);
		const upload = uploadsRef.current.get(id);
		if (upload && !upload.canceled) {
			void cancel(upload).catch(() => undefined);
		}
		setQueued((current) => current.filter((entry) => entry.id !== id));
	};

	const add = (added: File[]) =>
		setQueued((current) => [
			...current,
			...added.map(
				(file): QueuedFile => ({
					id: generateUUID(),
					file: renameChatFileForUpload(file),
					status: "staged",
					progress: 0,
				}),
			),
		]);

	return {
		props: enabled
			? {
					entries: queued.map(({ id, file, status, progress, error }) => ({
						id,
						name: file.name,
						status,
						progress,
						error,
					})),
					onStage: canStage ? add : undefined,
					onRetry: (id) => update(id, { status: "staged", error: undefined }),
					onRemove: committed ? undefined : remove,
				}
			: undefined,
		count: enabled ? queued.length : 0,
		staging: { stage, commit, discard },
		reset: () => {
			uploadsRef.current = new Map();
			removedRef.current = new Set();
			setLocked(false);
			setQueued([]);
		},
	};
}
