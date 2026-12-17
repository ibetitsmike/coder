// This file is fork code: stories for the fork-model-preferences experiment's
// part of the model picker.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { useState } from "react";
import { fn, screen, userEvent, within } from "storybook/test";
import type { ChatModelPreferenceValue } from "#/api/typesGenerated";
import { ModelSelector, type ModelSelectorOption } from "./ModelSelector";
import { MockModelSelectorOption } from "./modelSelectorFixtures";

const models: ModelSelectorOption[] = [
	{ ...MockModelSelectorOption, id: "gpt-4o", displayName: "GPT-4o" },
	{ ...MockModelSelectorOption, id: "gpt-4o-mini", displayName: "GPT-4o Mini" },
	{ ...MockModelSelectorOption, id: "o3-mini", displayName: "o3-mini" },
	{
		...MockModelSelectorOption,
		id: "claude-sonnet-4",
		provider: "anthropic",
		model: "claude-sonnet-4",
		displayName: "Claude Sonnet 4",
	},
];

type PickerProps = {
	value: string;
	initial: Record<string, ChatModelPreferenceValue>;
	retryLoad?: () => void;
};

const Picker: React.FC<PickerProps> = ({
	value: initialValue,
	initial,
	retryLoad,
}) => {
	const [value, setValue] = useState(initialValue);
	const [values, setValues] = useState(
		() => new Map<string, ChatModelPreferenceValue>(Object.entries(initial)),
	);
	return (
		<ModelSelector
			options={models}
			value={value}
			onValueChange={setValue}
			placeholder="Select model"
			preferences={{
				values,
				onChange: (modelId, preference) =>
					setValues((prev) => {
						const next = new Map(prev);
						if (preference === "default") {
							next.delete(modelId);
						} else {
							next.set(modelId, preference);
						}
						return next;
					}),
				retryLoad,
			}}
		/>
	);
};

const meta: Meta<typeof Picker> = {
	title: "modules/aiModels/ForkModelPreferences",
	component: Picker,
	args: {
		value: "gpt-4o",
		initial: { "claude-sonnet-4": "favorite", "o3-mini": "hidden" },
	},
};

export default meta;
type Story = StoryObj<typeof Picker>;

const openPicker = async (canvasElement: HTMLElement) => {
	await userEvent.click(within(canvasElement).getByRole("combobox"));
	return screen.findByRole("listbox");
};

export const FavoritesAndHidden: Story = {
	play: async ({ canvasElement }) => {
		await openPicker(canvasElement);
	},
};

export const ShowAll: Story = {
	play: async ({ canvasElement }) => {
		const listbox = await openPicker(canvasElement);
		await userEvent.click(
			within(listbox).getByRole("option", { name: "Show all (1 hidden)" }),
		);
	},
};

export const ActiveModelHidden: Story = {
	args: { value: "o3-mini", initial: { "o3-mini": "hidden" } },
	play: async ({ canvasElement }) => {
		await openPicker(canvasElement);
	},
};

export const PreferencesLoadFailed: Story = {
	args: { initial: {}, retryLoad: fn() },
	play: async ({ canvasElement }) => {
		await openPicker(canvasElement);
	},
};
