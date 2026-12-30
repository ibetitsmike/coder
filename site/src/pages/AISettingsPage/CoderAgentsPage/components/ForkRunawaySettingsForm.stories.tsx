// This file is fork code: stories for the fork-runaway-guard experiment's
// organization settings form.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, userEvent, within } from "storybook/test";
import { mockApiError } from "#/testHelpers/entities";
import {
	MockForkOrganizationRunawaySettings,
	MockForkRunawayDefaults,
} from "#/testHelpers/forkRunawaySettings";
import { ForkRunawaySettingsForm } from "./ForkRunawaySettingsForm";

const meta = {
	title:
		"pages/AISettingsPage/CoderAgentsPage/components/ForkRunawaySettingsForm",
	component: ForkRunawaySettingsForm,
	args: {
		settings: MockForkOrganizationRunawaySettings,
		isLoading: false,
		loadError: null,
		canEdit: true,
		onSave: fn(),
		isSaving: false,
		saveError: null,
	},
} satisfies Meta<typeof ForkRunawaySettingsForm>;

export default meta;
type Story = StoryObj<typeof ForkRunawaySettingsForm>;

export const CustomValues: Story = {};

export const Defaults: Story = {
	args: {
		settings: {
			organization: {},
			default: MockForkRunawayDefaults,
			effective: MockForkRunawayDefaults,
		},
	},
};

/** The default pause of 30 moves to 41, one above the set hint. */
export const OnlyHint: Story = {
	args: {
		settings: {
			organization: { same_result_hint: 40 },
			default: MockForkRunawayDefaults,
			effective: {
				...MockForkRunawayDefaults,
				same_result_hint: 40,
				same_result_pause: 41,
			},
		},
	},
};

/** The default hint of 15 moves to 4, one below the set pause. */
export const OnlyPause: Story = {
	args: {
		settings: {
			organization: { same_result_pause: 5 },
			default: MockForkRunawayDefaults,
			effective: {
				...MockForkRunawayDefaults,
				same_result_hint: 4,
				same_result_pause: 5,
			},
		},
	},
};

export const DetectionPauses: Story = {
	args: {
		settings: {
			organization: { mode: "pause" },
			default: MockForkRunawayDefaults,
			effective: { ...MockForkRunawayDefaults, mode: "pause" },
		},
	},
};

export const DetectionOff: Story = {
	args: {
		settings: {
			organization: { mode: "off" },
			default: MockForkRunawayDefaults,
			effective: { ...MockForkRunawayDefaults, mode: "off" },
		},
	},
};

export const Edited: Story = {
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await userEvent.click(canvas.getByRole("radio", { name: "Off" }));
		await userEvent.type(canvas.getByLabelText("Chats per user"), "500");
	},
};

export const Saving: Story = {
	args: { isSaving: true },
};

/** The same limit in another form: the Save button goes, and "Saved" shows. */
export const Saved: Story = {
	args: { onSave: (_, { onSuccess }) => onSuccess?.() },
	play: async ({ canvasElement }) => {
		const input = within(canvasElement).getByLabelText("Workspaces per user");
		await userEvent.clear(input);
		await userEvent.type(input, "050{Enter}");
	},
};

export const ReadOnly: Story = {
	args: { canEdit: false },
};

export const Loading: Story = {
	args: { settings: undefined, isLoading: true },
};

export const LoadError: Story = {
	args: {
		settings: undefined,
		loadError: mockApiError({
			message: "Failed to load the organization's runaway settings.",
		}),
	},
};

export const RefetchError: Story = {
	args: {
		loadError: mockApiError({
			message: "Failed to refresh the organization's runaway settings.",
		}),
	},
};

export const SaveError: Story = {
	args: {
		saveError: mockApiError({ message: "Invalid runaway settings." }),
	},
};

export const InvalidValue: Story = {
	play: async ({ canvasElement }) => {
		await userEvent.type(
			within(canvasElement).getByLabelText("Chats per user"),
			"10001",
		);
		await userEvent.tab();
	},
};

export const HintNotBelowPause: Story = {
	play: async ({ canvasElement }) => {
		const rule = within(canvasElement).getByRole("group", {
			name: "Same result",
		});
		const hint = within(rule).getByLabelText("Hint");
		await userEvent.clear(hint);
		await userEvent.type(hint, "40");
		await userEvent.tab();
	},
};

export const Mobile: Story = {
	globals: { viewport: { value: "iphone12", isRotated: false } },
	parameters: { pixel: { matrix: { viewports: ["phone"] } } },
};
