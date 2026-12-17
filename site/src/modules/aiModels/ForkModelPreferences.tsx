// This file is fork code: the fork-model-preferences experiment's part of the
// model picker. ModelSelector applies the preferences only when a caller
// passes them, so admin pickers keep showing every model.

import { EyeIcon, EyeOffIcon, StarIcon } from "lucide-react";
import { useLayoutEffect, useRef } from "react";
import type { ChatModelPreferenceValue } from "#/api/typesGenerated";

export type ForkModelPreferences = {
	/** The stored preference per model ID. A model without one shows as usual. */
	values: ReadonlyMap<string, ChatModelPreferenceValue>;
	onChange: (modelId: string, preference: ChatModelPreferenceValue) => void;
	/**
	 * Set when the preferences failed to load and no earlier copy is cached.
	 * The picker then shows every model in catalog order and offers a retry.
	 */
	retryLoad?: () => void;
};

/**
 * Splits the options into favorites and the rest, both in catalog order.
 * Hidden models are left out unless showAll is set, except the selected
 * model, which always stays so the active model can be identified.
 * hiddenCount counts the hidden models that showAll would add.
 */
export const arrangeForkModelOptions = <T extends { id: string }>(
	options: readonly T[],
	values: ReadonlyMap<string, ChatModelPreferenceValue>,
	showAll: boolean,
	selectedId: string | undefined,
) => {
	const favorites: T[] = [];
	const others: T[] = [];
	let hiddenCount = 0;
	for (const option of options) {
		const preference = values.get(option.id);
		if (preference === "favorite") {
			favorites.push(option);
			continue;
		}
		if (preference === "hidden" && option.id !== selectedId) {
			hiddenCount++;
			if (!showAll) {
				continue;
			}
		}
		others.push(option);
	}
	return { favorites, others, hiddenCount };
};

/**
 * Keeps keyboard focus in the picker when a saved preference moves a model
 * to another group or out of the list, which unmounts the focused toggle.
 * Call remember before a change. After the render that dropped the focus,
 * it moves to the toggle with the same name, or else to the search input.
 */
export const useForkToggleFocus = (open: boolean) => {
	const containerRef = useRef<HTMLDivElement>(null);
	const labelRef = useRef<string | null>(null);
	useLayoutEffect(() => {
		const container = containerRef.current;
		const label = labelRef.current;
		if (!open) {
			labelRef.current = null;
			return;
		}
		const active = document.activeElement;
		if (!container || !label || (active && active !== document.body)) {
			return;
		}
		labelRef.current = null;
		const toggle = Array.from(container.querySelectorAll("button")).find(
			(button) => button.getAttribute("aria-label") === label,
		);
		(toggle ?? container.querySelector<HTMLElement>("[cmdk-input]"))?.focus();
	});
	const remember = () => {
		const active = document.activeElement;
		labelRef.current =
			active instanceof HTMLButtonElement &&
			containerRef.current?.contains(active)
				? active.getAttribute("aria-label")
				: null;
	};
	return { containerRef, remember };
};

type ForkModelOptionActionsProps = {
	modelName: string;
	preference: ChatModelPreferenceValue | undefined;
	onChange: (preference: ChatModelPreferenceValue) => void;
};

/** The favorite and hide toggles of one model row. */
export const ForkModelOptionActions: React.FC<ForkModelOptionActionsProps> = ({
	modelName,
	preference,
	onChange,
}) => {
	const isFavorite = preference === "favorite";
	const isHidden = preference === "hidden";
	const buttonClassName =
		"inline-flex size-5 shrink-0 items-center justify-center rounded-sm border-none bg-transparent p-0 text-content-secondary hover:text-content-primary focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-content-link";
	// The row selects the model on click, and the list selects the active row
	// on Enter, so neither event of a toggle may reach them.
	const toggle =
		(next: ChatModelPreferenceValue) => (event: React.MouseEvent) => {
			event.stopPropagation();
			onChange(next);
		};
	const stopEnter = (event: React.KeyboardEvent) => {
		if (event.key === "Enter") {
			event.stopPropagation();
		}
	};
	return (
		<span className="flex shrink-0 items-center gap-0.5">
			{isHidden && (
				<span className="rounded bg-surface-secondary px-1 text-2xs text-content-secondary">
					Hidden
				</span>
			)}
			<button
				type="button"
				aria-label={`Favorite ${modelName}`}
				aria-pressed={isFavorite}
				className={buttonClassName}
				onClick={toggle(isFavorite ? "default" : "favorite")}
				onKeyDown={stopEnter}
			>
				<StarIcon
					aria-hidden="true"
					className="size-3.5"
					fill={isFavorite ? "currentColor" : "none"}
				/>
			</button>
			<button
				type="button"
				aria-label={`Hide ${modelName}`}
				aria-pressed={isHidden}
				className={buttonClassName}
				onClick={toggle(isHidden ? "default" : "hidden")}
				onKeyDown={stopEnter}
			>
				{isHidden ? (
					<EyeIcon aria-hidden="true" className="size-3.5" />
				) : (
					<EyeOffIcon aria-hidden="true" className="size-3.5" />
				)}
			</button>
		</span>
	);
};
