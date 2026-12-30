// This file is fork code: stories for the fork-chat-stored-files experiment's
// maximum file size form.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, userEvent, within } from "storybook/test";
import { mockApiError } from "#/testHelpers/entities";
import { MockStoredFilesConfig } from "#/testHelpers/forkStoredFiles";
import { ForkStoredFilesSettings } from "./ForkStoredFilesSettings";

const meta = {
	title:
		"pages/AISettingsPage/CoderAgentsPage/components/ForkStoredFilesSettings",
	component: ForkStoredFilesSettings,
	args: {
		setting: MockStoredFilesConfig,
		isLoading: false,
		loadError: null,
		onSave: fn(),
		isSaving: false,
		saveError: null,
	},
} satisfies Meta<typeof ForkStoredFilesSettings>;

export default meta;
type Story = StoryObj<typeof ForkStoredFilesSettings>;

export const Default: Story = {};

export const Loading: Story = {
	args: { setting: undefined, isLoading: true },
};

export const LoadError: Story = {
	args: {
		setting: undefined,
		loadError: mockApiError({
			message: "Failed to read the stored chat files setting.",
		}),
	},
};

/** A refetch failed after the first load, while the form has a draft. */
export const RefetchError: Story = {
	args: { loadError: LoadError.args?.loadError },
	play: async ({ canvasElement }) => {
		await enter(canvasElement, "20");
	},
};

const enter = async (canvasElement: HTMLElement, value: string) => {
	const input = within(canvasElement).getByLabelText(
		"Maximum file size in MiB",
	);
	await userEvent.clear(input);
	await userEvent.type(input, value);
};

export const Invalid: Story = {
	play: async ({ canvasElement }) => {
		await enter(canvasElement, "101");
		await userEvent.tab();
	},
};

/** The same size in another form: the Save button goes, and "Saved" shows. */
export const Saved: Story = {
	args: { onSave: (_, { onSuccess }) => onSuccess?.() },
	play: async ({ canvasElement }) => {
		await enter(canvasElement, "12.0{Enter}");
	},
};

export const SaveError: Story = {
	args: {
		saveError: mockApiError({
			message: "Failed to update the stored chat files setting.",
		}),
	},
};
