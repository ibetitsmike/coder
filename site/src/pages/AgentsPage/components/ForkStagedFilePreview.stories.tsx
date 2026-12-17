// This file is fork code for the fork-staged-attachments experiment.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn } from "storybook/test";
import { MockForkChatStagedFile } from "#/testHelpers/forkStagedFiles";
import { ForkStagedFilePreview } from "./ForkStagedFilePreview";

const meta: Meta<typeof ForkStagedFilePreview> = {
	title: "pages/AgentsPage/ForkStagedFilePreview",
	component: ForkStagedFilePreview,
	args: {
		entries: [],
		onRetry: fn(),
		onRemove: fn(),
	},
};

export default meta;
type Story = StoryObj<typeof ForkStagedFilePreview>;

export const Uploading: Story = {
	args: {
		entries: [
			{
				id: "upload-1",
				name: "dataset.zip",
				status: "uploading",
				progress: 0.42,
			},
		],
	},
};

export const Staged: Story = {
	args: {
		entries: [
			{
				id: MockForkChatStagedFile.id,
				name: MockForkChatStagedFile.name,
				status: "staged",
			},
		],
	},
};

export const UploadError: Story = {
	args: {
		entries: [
			{
				id: "upload-1",
				name: "report.pdf",
				status: "error",
				error: "File is larger than the staged file limit.",
			},
		],
	},
};

export const ListError: Story = {
	args: {
		listError: "Network error",
		onReload: fn(),
	},
};

export const Mixed: Story = {
	args: {
		listError: "Network error",
		onReload: fn(),
		entries: [
			...(Uploading.args?.entries ?? []),
			...(Staged.args?.entries ?? []),
			...(UploadError.args?.entries ?? []),
		],
	},
};
