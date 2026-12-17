// This file is fork code: stories for the fork-model-preferences experiment's
// part of the model picker.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { useState } from "react";
import { expect, screen, userEvent, within } from "storybook/test";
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
};

const Picker: React.FC<PickerProps> = ({ value: initialValue, initial }) => {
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

export const FavoritesAndHidden: Story = {
	play: async ({ canvasElement }) => {
		await userEvent.click(within(canvasElement).getByRole("combobox"));
		const listbox = await screen.findByRole("listbox");
		const favorites = within(listbox).getByRole("group", {
			name: "Favorites",
		});
		await expect(
			within(favorites).getByText("Claude Sonnet 4"),
		).toBeInTheDocument();
		await expect(within(listbox).queryByText("o3-mini")).toBeNull();

		await userEvent.click(within(listbox).getByText("Show all (1 hidden)"));
		await expect(within(listbox).getByText("o3-mini")).toBeInTheDocument();
	},
};

export const ActiveModelHidden: Story = {
	args: { value: "o3-mini", initial: { "o3-mini": "hidden" } },
	play: async ({ canvasElement }) => {
		await userEvent.click(within(canvasElement).getByRole("combobox"));
		const listbox = await screen.findByRole("listbox");
		await expect(within(listbox).getByText("o3-mini")).toBeInTheDocument();
		await expect(within(listbox).getByText("Hidden")).toBeInTheDocument();
	},
};
