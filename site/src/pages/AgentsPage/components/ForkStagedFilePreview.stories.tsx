// This file is fork code for the fork-staged-attachments experiment.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { expect, fn, userEvent, within } from "storybook/test";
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
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await expect(canvas.getByText("Staging 42%")).toBeVisible();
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
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await expect(
			canvas.getByText("Copied to the workspace once the chat has one"),
		).toBeVisible();
		await expect(
			canvas.queryByRole("button", {
				name: `Retry ${MockForkChatStagedFile.name}`,
			}),
		).toBeNull();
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
	play: async ({ canvasElement, args }) => {
		const canvas = within(canvasElement);
		await expect(
			canvas.getByText("File is larger than the staged file limit."),
		).toBeVisible();
		await userEvent.click(
			canvas.getByRole("button", { name: "Retry report.pdf" }),
		);
		await expect(args.onRetry).toHaveBeenCalledWith("upload-1");
	},
};

export const ListError: Story = {
	args: {
		listError: "Network error",
		onReload: fn(),
	},
	play: async ({ canvasElement, args }) => {
		const canvas = within(canvasElement);
		await expect(canvas.getByRole("alert")).toHaveTextContent(
			"Staged files could not load: Network error",
		);
		await userEvent.click(
			canvas.getByRole("button", { name: "Reload staged files" }),
		);
		await expect(args.onReload).toHaveBeenCalledOnce();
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
