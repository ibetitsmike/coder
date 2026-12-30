import { useState } from "react";

const hasSameEntries = <K, V>(
	a: ReadonlyMap<K, V>,
	b: ReadonlyMap<K, V>,
): boolean =>
	a.size === b.size &&
	Array.from(a).every(([key, value]) => b.has(key) && b.get(key) === value);

/**
 * Returns the last map while the entries stay the same. The timeline passes
 * its maps to every message, so a new map with the same entries would render
 * every tool card again.
 */
export const useForkStableMap = <M extends ReadonlyMap<unknown, unknown>>(
	map: M,
): M => {
	// Not a state update: a map with new keys on each render would loop.
	const [keepStable] = useState(() => {
		let last = map;
		return (next: M): M => {
			if (!hasSameEntries(last, next)) {
				last = next;
			}
			return last;
		};
	});
	return keepStable(map);
};
