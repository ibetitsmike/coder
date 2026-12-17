// This file is fork code for the fork-staged-attachments experiment.

import { useRef, useState } from "react";
import { useMutation } from "react-query";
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

type Upload = { chatId: string; uploadId: string; controller: AbortController };

/**
 * Queues the files that need a workspace on the new chat page, where no chat
 * exists yet to stage them for. The submit creates the chat, stages every
 * queued file for it with stageForChat, and sends their IDs with the first
 * message. A failed submit keeps every file, so the next submit stages them
 * again for the chat it creates. Returns no props while the experiment is
 * off.
 */
export function useForkNewChatStagedFiles(canStage: boolean): {
	props: ForkStagedFilesProps | undefined;
	count: number;
	/** Stages the queued files for a new chat and returns their IDs. */
	stageForChat: (chatId: string) => Promise<readonly string[]>;
	reset: () => void;
} {
	const enabled = useStagedAttachmentsExperiment();
	const [queued, setQueued] = useState<readonly QueuedFile[]>([]);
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
		onError: (error) => toast.error(formatAgentAttachmentUploadError(error)),
	});

	const update = (id: string, change: Partial<QueuedFile>) =>
		setQueued((current) =>
			current.map((entry) =>
				entry.id === id ? { ...entry, ...change } : entry,
			),
		);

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
			update(entry.id, { status: "staged" });
			return staged.id;
		} catch (error) {
			if (upload.controller.signal.aborted) {
				return undefined;
			}
			update(entry.id, {
				status: "error",
				error: formatAgentAttachmentUploadError(error),
			});
			throw error;
		} finally {
			uploadsRef.current.delete(entry.id);
		}
	};

	// A removal during the submit cancels the upload by its ID, so its file
	// never joins the first message.
	const stageForChat = async (chatId: string) => {
		const ids: string[] = [];
		for (const entry of queued) {
			if (removedRef.current.has(entry.id)) {
				continue;
			}
			const id = await uploadOne(chatId, entry);
			if (id !== undefined && !removedRef.current.has(entry.id)) {
				ids.push(id);
			}
		}
		return ids;
	};

	const remove = (id: string) => {
		removedRef.current.add(id);
		const upload = uploadsRef.current.get(id);
		if (upload) {
			upload.controller.abort();
			cancelMutation.mutate(upload);
		}
		setQueued((current) => current.filter((entry) => entry.id !== id));
	};

	const stage = (files: File[]) =>
		setQueued((current) => [
			...current,
			...files.map(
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
					onStage: canStage ? stage : undefined,
					onRetry: (id) => update(id, { status: "staged", error: undefined }),
					onRemove: remove,
				}
			: undefined,
		count: enabled ? queued.length : 0,
		stageForChat,
		reset: () => setQueued([]),
	};
}
