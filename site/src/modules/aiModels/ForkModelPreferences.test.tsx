import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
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

	const optionNames = (listbox: HTMLElement) =>
		within(listbox)
			.getAllByRole("option")
			.map((el) => el.getAttribute("data-value") ?? "");

	it("shows every model in catalog order without preferences", async () => {
		const { listbox } = await openPicker({});
		expect(within(listbox).queryByText("Favorites")).not.toBeInTheDocument();
		expect(
			within(listbox).queryByRole("button", { name: /^Favorite / }),
		).not.toBeInTheDocument();
		expect(within(listbox).queryByText(/Show all/)).not.toBeInTheDocument();
		expect(within(listbox).getAllByRole("option")).toHaveLength(4);
	});

	it("lists favorites first and omits hidden models until Show all", async () => {
		const { user, listbox } = await openPicker({
			preferences: preferencesOf({ gamma: "favorite", beta: "hidden" }),
		});
		const favorites = within(listbox).getByRole("group", {
			name: "Favorites",
		});
		expect(within(favorites).getByText("gamma")).toBeInTheDocument();
		expect(within(listbox).queryByText("beta")).not.toBeInTheDocument();
		expect(optionNames(listbox)[0]).toContain("gamma");

		await user.click(within(listbox).getByText("Show all (1 hidden)"));
		expect(within(listbox).getByText("beta")).toBeInTheDocument();
		// Show all adds only the catalog's models, never one from preferences.
		expect(
			within(listbox).getAllByText(/^(alpha|beta|gamma|delta)$/),
		).toHaveLength(4);
	});

	it("shows the active model even when it is hidden", async () => {
		const { listbox, trigger } = await openPicker({
			value: "beta",
			preferences: preferencesOf({ beta: "hidden" }),
		});
		expect(within(listbox).getByText("beta")).toBeInTheDocument();
		expect(within(listbox).getByText("Hidden")).toBeInTheDocument();
		expect(within(listbox).queryByText(/Show all/)).not.toBeInTheDocument();
		expect(trigger).toHaveTextContent("beta");
	});

	it("favorites, hides and restores without selecting the row", async () => {
		const onChange = vi.fn();
		const { user, onValueChange, listbox } = await openPicker({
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

		await user.click(within(listbox).getByText("Show all (1 hidden)"));
		await user.click(
			within(listbox).getByRole("button", { name: "Hide delta" }),
		);
		expect(onChange).toHaveBeenLastCalledWith("delta", "default");

		within(listbox).getByRole("button", { name: "Favorite alpha" }).focus();
		await user.keyboard("{Enter}");
		expect(onChange).toHaveBeenLastCalledWith("alpha", "favorite");

		expect(onValueChange).not.toHaveBeenCalled();
		expect(screen.getByRole("listbox")).toBeInTheDocument();
	});

	it("keeps a disabled active favorite out of the list", async () => {
		// The catalog drops a disabled model, so it is not an option even when
		// it is the chat's model and a favorite.
		const { listbox, trigger } = await openPicker({
			value: "disabled-model",
			preferences: preferencesOf({ "disabled-model": "favorite" }),
		});
		expect(within(listbox).queryByText("Favorites")).not.toBeInTheDocument();
		expect(within(listbox).getAllByRole("option")).toHaveLength(4);
		expect(trigger).toHaveTextContent("Select model");
	});
});
