import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { describe, expect, it, vi } from "vitest";
import type { ChatModelPreferenceValue } from "#/api/typesGenerated";
import { renderComponent } from "#/testHelpers/renderHelpers";
import {
	arrangeForkModelOptions,
	type ForkModelPreferences,
} from "./ForkModelPreferences";
import { ModelSelector, type ModelSelectorOption } from "./ModelSelector";

const option = (id: string, provider = "openai"): ModelSelectorOption => ({
	id,
	provider,
	model: id,
	displayName: id,
});

const options = [
	option("alpha"),
	option("beta"),
	option("gamma"),
	option("delta", "anthropic"),
];

const preferencesOf = (
	entries: Record<string, ChatModelPreferenceValue>,
	onChange = vi.fn(),
): ForkModelPreferences => ({
	values: new Map(Object.entries(entries)),
	onChange,
});

const ids = (list: readonly { id: string }[]) => list.map((o) => o.id);

describe("arrangeForkModelOptions", () => {
	it("puts favorites first and leaves hidden models out", () => {
		const values = new Map<string, ChatModelPreferenceValue>([
			["gamma", "favorite"],
			["beta", "hidden"],
		]);
		const arranged = arrangeForkModelOptions(options, values, false, "alpha");
		expect(ids(arranged.favorites)).toEqual(["gamma"]);
		expect(ids(arranged.others)).toEqual(["alpha", "delta"]);
		expect(arranged.hiddenCount).toBe(1);
	});

	it("adds hidden models back with showAll", () => {
		const values = new Map<string, ChatModelPreferenceValue>([
			["beta", "hidden"],
		]);
		const arranged = arrangeForkModelOptions(options, values, true, "alpha");
		expect(ids(arranged.others)).toEqual(["alpha", "beta", "gamma", "delta"]);
		expect(arranged.hiddenCount).toBe(1);
	});

	it("keeps the selected model even when it is hidden", () => {
		const values = new Map<string, ChatModelPreferenceValue>([
			["beta", "hidden"],
		]);
		const arranged = arrangeForkModelOptions(options, values, false, "beta");
		expect(ids(arranged.others)).toContain("beta");
		expect(arranged.hiddenCount).toBe(0);
	});

	it("ignores preferences of models outside the options", () => {
		// A preference for a disabled, removed or revoked model must not add
		// it to the list, with or without showAll.
		const values = new Map<string, ChatModelPreferenceValue>([
			["removed", "favorite"],
			["revoked", "hidden"],
		]);
		const arranged = arrangeForkModelOptions(options, values, true, "removed");
		expect(arranged.favorites).toEqual([]);
		expect(ids(arranged.others)).toEqual(ids(options));
		expect(arranged.hiddenCount).toBe(0);
	});
});

describe("ModelSelector with preferences", () => {
	const openPicker = async (
		props: Partial<React.ComponentProps<typeof ModelSelector>>,
	) => {
		const user = userEvent.setup();
		const onValueChange = vi.fn();
		renderComponent(
			<ModelSelector
				options={options}
				value="alpha"
				onValueChange={onValueChange}
				placeholder="Select model"
				{...props}
			/>,
		);
		const trigger = screen.getByRole("combobox");
		await user.click(trigger);
		const listbox = await screen.findByRole("listbox");
		return { user, onValueChange, listbox, trigger };
	};

	it("selects a hidden model after Show all", async () => {
		const { user, onValueChange, listbox } = await openPicker({
			preferences: preferencesOf({ gamma: "favorite", beta: "hidden" }),
		});
		await user.click(
			within(listbox).getByRole("option", { name: "Show all (1 hidden)" }),
		);
		await user.click(within(listbox).getByRole("option", { name: /^beta/ }));
		expect(onValueChange).toHaveBeenCalledWith("beta");
	});

	it("favorites, hides and restores without selecting the row", async () => {
		const onChange = vi.fn();
		const { user, onValueChange, listbox, trigger } = await openPicker({
			preferences: preferencesOf(
				{ gamma: "favorite", delta: "hidden" },
				onChange,
			),
		});

		await user.click(
			within(listbox).getByRole("button", { name: "Favorite beta" }),
		);
		expect(onChange).toHaveBeenLastCalledWith("beta", "favorite");
		await user.click(
			within(listbox).getByRole("button", { name: "Favorite gamma" }),
		);
		expect(onChange).toHaveBeenLastCalledWith("gamma", "default");
		await user.click(
			within(listbox).getByRole("button", { name: "Hide beta" }),
		);
		expect(onChange).toHaveBeenLastCalledWith("beta", "hidden");

		await user.click(
			within(listbox).getByRole("option", { name: "Show all (1 hidden)" }),
		);
		await user.click(
			within(listbox).getByRole("button", { name: "Hide delta" }),
		);
		expect(onChange).toHaveBeenLastCalledWith("delta", "default");

		within(listbox).getByRole("button", { name: "Favorite alpha" }).focus();
		await user.keyboard("{Enter}");
		expect(onChange).toHaveBeenLastCalledWith("alpha", "favorite");

		expect(onValueChange).not.toHaveBeenCalled();
		expect(trigger).toHaveAttribute("aria-expanded", "true");
	});

	it("keeps keyboard focus when a toggle moves or hides its model", async () => {
		const StatefulPicker: React.FC = () => {
			const [values, setValues] = useState(
				() => new Map<string, ChatModelPreferenceValue>(),
			);
			return (
				<ModelSelector
					options={options}
					value="alpha"
					onValueChange={vi.fn()}
					preferences={{
						values,
						onChange: (modelId, preference) =>
							setValues((prev) => new Map(prev).set(modelId, preference)),
					}}
				/>
			);
		};
		const user = userEvent.setup();
		renderComponent(<StatefulPicker />);
		await user.click(screen.getByRole("combobox"));
		const listbox = await screen.findByRole("listbox");

		within(listbox).getByRole("button", { name: "Favorite beta" }).focus();
		await user.keyboard("{Enter}");
		expect(
			within(listbox).getByRole("button", { name: "Favorite beta" }),
		).toHaveAttribute("aria-pressed", "true");
		expect(
			within(listbox).getByRole("button", { name: "Favorite beta" }),
		).toHaveFocus();

		within(listbox).getByRole("button", { name: "Hide delta" }).focus();
		await user.keyboard("{Enter}");
		expect(screen.getByPlaceholderText("Search...")).toHaveFocus();
	});

	it("offers a retry when the preferences failed to load", async () => {
		const retryLoad = vi.fn();
		const { user, onValueChange, listbox } = await openPicker({
			preferences: { values: new Map(), onChange: vi.fn(), retryLoad },
		});
		await user.click(
			within(listbox).getByRole("option", {
				name: "Couldn't load your model preferences. Retry",
			}),
		);
		expect(retryLoad).toHaveBeenCalledTimes(1);
		expect(onValueChange).not.toHaveBeenCalled();
	});
});
