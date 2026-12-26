import { spyOn, userEvent, within } from "storybook/test";
import { API } from "#/api/api";
import type { ForkChatStoredFilesConfig } from "#/api/typesGenerated";
import { mockAxiosError } from "./entities";
import { createMockFile } from "./files";

// This file is fork code: the fork-chat-stored-files experiment in the stories
// of both composers.

const mib = 1024 * 1024;

export const MockStoredFilesConfig: ForkChatStoredFilesConfig = {
	max_bytes: 12 * mib,
};

/** Attaches a running upload, a refused file, and a file over the limit. */
export const attachStoredFiles = async (canvasElement: HTMLElement) => {
	const canvas = within(canvasElement);
	spyOn(API.experimental, "uploadChatFile").mockImplementation(
		async (file, _organizationId, config) => {
			if (file.name === "refused.zip") {
				throw mockAxiosError({ status: 413, message: "File too large." });
			}
			config?.onUploadProgress?.({
				loaded: 42,
				total: 100,
				bytes: 42,
				lengthComputable: true,
			});
			return new Promise(() => {});
		},
	);
	await userEvent.upload(
		await canvas.findByTestId("chat-attachment-file-input"),
		[
			createMockFile("huge.zip", "application/zip", 11 * mib),
			createMockFile("refused.zip", "application/zip"),
			createMockFile("too-large.zip", "application/zip", 13 * mib),
		],
	);
	const errors = await canvas.findAllByRole("img", { name: "Upload error" });
	await userEvent.hover(errors[errors.length - 1]);
};
