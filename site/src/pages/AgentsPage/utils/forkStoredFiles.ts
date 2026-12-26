import { isAxiosError } from "axios";
import { API } from "#/api/api";
import {
	MaxChatFileSizeBytes,
	type UploadChatFileResponse,
} from "#/api/typesGenerated";
import {
	isChatAttachmentFile,
	isRasterImageMediaType,
} from "./chatAttachments";

// This file is fork code: the composer's side of fork-chat-stored-files, which
// lets a user attach a file that the model cannot read.

/** Set while the experiment is on. */
export type ForkStoredFiles = { maxBytes?: number };

/** What an upload shows with the experiment on. */
export type ForkUploadState = {
	/** Whole percent sent. The server still works on the file at 100. */
	progress?: number;
	/** The same file can succeed later. */
	canRetry?: boolean;
	/** Set by the server for a file that the model cannot read. */
	storedFileSize?: number;
};

/** The part of an upload's state that only a stored file has. */
export const storedUpload = (
	storedFileSize: number | undefined,
): { fork?: ForkUploadState } =>
	storedFileSize === undefined ? {} : { fork: { storedFileSize } };

/**
 * Reports whether the model reads the file as it is, as far as the browser can
 * tell. An image over the limit counts, because it is made smaller first.
 */
export const isInlineChatFile = (file: File): boolean =>
	isChatAttachmentFile(file) &&
	(file.size <= MaxChatFileSizeBytes || isRasterImageMediaType(file.type));

/** The largest size worth uploading. The server keeps the last word. */
export const chatFileUploadLimit = (
	file: File,
	storedFiles: ForkStoredFiles | undefined,
): number => {
	if (!storedFiles) {
		return MaxChatFileSizeBytes;
	}
	const maxBytes = storedFiles.maxBytes ?? Number.POSITIVE_INFINITY;
	return isChatAttachmentFile(file)
		? Math.max(maxBytes, MaxChatFileSizeBytes)
		: maxBytes;
};

const maxBusyRetries = 3;
const maxRetryDelaySeconds = 30;

const waitFor = (ms: number, signal: AbortSignal) =>
	new Promise<void>((resolve, reject) => {
		const timer = setTimeout(resolve, ms);
		signal.addEventListener("abort", () => {
			clearTimeout(timer);
			reject(signal.reason);
		});
	});

/** Uploads with progress, and waits while the server is busy with others. */
export const uploadForkChatFile = async (
	file: File,
	organizationId: string,
	signal: AbortSignal,
	onProgress: (percent: number) => void,
): Promise<UploadChatFileResponse> => {
	let shown = -1;
	const report = (percent: number) => {
		if (percent !== shown) {
			shown = percent;
			onProgress(percent);
		}
	};
	for (let retries = 0; ; retries++) {
		try {
			return await API.experimental.uploadChatFile(file, organizationId, {
				signal,
				onUploadProgress: ({ loaded, total }) =>
					report(total ? Math.floor((loaded / total) * 100) : 0),
			});
		} catch (error) {
			if (
				retries >= maxBusyRetries ||
				!isAxiosError(error) ||
				error.response?.status !== 503
			) {
				throw error;
			}
			const seconds = Number(error.response.headers["retry-after"]) || 5;
			report(0);
			await waitFor(Math.min(seconds, maxRetryDelaySeconds) * 1000, signal);
		}
	}
};

/** A refusal by the server is final. A lost connection or a busy server is not. */
export const canRetryUpload = (
	error: unknown,
	storedFiles: ForkStoredFiles | undefined,
): boolean => {
	if (!storedFiles) {
		return false;
	}
	const status = isAxiosError(error) ? error.response?.status : undefined;
	return status === undefined || status >= 500;
};
