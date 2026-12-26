// This file is fork code: stories for the fork-chat-stored-files experiment's
// maximum file size form.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, userEvent, within } from "storybook/test";
import type { ForkChatStoredFilesConfig } from "#/api/typesGenerated";
import { mockApiError } from "#/testHelpers/entities";
import { ForkStoredFilesSettings } from "./ForkStoredFilesSettings";

const mockStoredFilesConfig: ForkChatStoredFilesConfig = {
	max_bytes: 50 * 1024 * 1024,
};

const meta = {
	title:
		"pages/AISettingsPage/CoderAgentsPage/components/ForkStoredFilesSettings",
	component: ForkStoredFilesSettings,
	args: {
		setting: mockStoredFilesConfig,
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
		await enter(canvasElement, "50.0{Enter}");
	},
};

export const SaveError: Story = {
	args: {
		saveError: mockApiError({
			message: "Failed to update the stored chat files setting.",
		}),
	},
};
