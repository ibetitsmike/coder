// This file is fork code: stories for the fork-chat-stored-files experiment's
// maximum file size form.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { expect, fn, userEvent, within } from "storybook/test";
import { mockApiError } from "#/testHelpers/entities";
import { ForkStoredFilesSettings } from "./ForkStoredFilesSettings";

const meta = {
	title:
		"pages/AISettingsPage/CoderAgentsPage/components/ForkStoredFilesSettings",
	component: ForkStoredFilesSettings,
	args: {
		setting: { max_bytes: 50 * 1024 * 1024 },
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

export const Invalid: Story = {
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		const input = canvas.getByLabelText("Maximum file size in MiB");
		await userEvent.clear(input);
		await userEvent.type(input, "101");
		await userEvent.tab();
		await canvas.findByText("Enter a size from 1 byte to 100 MiB.");
		await expect(canvas.getByRole("button", { name: "Save" })).toBeDisabled();
	},
};

export const SaveError: Story = {
	args: {
		saveError: mockApiError({
			message: "Failed to update the stored chat files setting.",
		}),
	},
};
