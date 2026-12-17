// This file is fork code: it ties the response blocks of assistant replies
// to the parts they render, and finds the quote of an inline comment of the
// fork-versioned-parts experiment in a rendered reply, as
// docs/fork/versioned-message-parts.md describes. Upstream files only call
// into it.

import type {
	ChatInlineCommentPayload,
	ChatMessage,
} from "#/api/typesGenerated";
import type {
	ParsedMessageContent,
	ParsedMessageEntry,
	RenderBlock,
} from "./types";

/** The assistant message and the text part that a response block renders. */
type ForkResponseSource = { messageId: number; partIndex: number };

// Keyed by block object, so the tag follows a block through the timeline's
// grouping without a field on the upstream block type.
const responseSources = new WeakMap<RenderBlock, ForkResponseSource>();

/**
 * Tags each response block of an assistant message with the first text part
 * that it renders, and returns parsed unchanged.
 */
export const forkTagResponseSources = (
	message: ChatMessage,
	parsed: ParsedMessageContent,
): ParsedMessageContent => {
	if (message.role !== "assistant") {
		return parsed;
	}
	for (const [index, part] of (message.content ?? []).entries()) {
		if (part.type !== "text") {
			continue;
		}
		let blockIndex = parsed.partBlockIndices[index] ?? -1;
		// Text goes before trailing citations, so the newest block may be
		// the citations that follow it.
		if (parsed.blocks[blockIndex]?.type === "sources") {
			blockIndex -= 1;
		}
		const block = parsed.blocks[blockIndex];
		if (block?.type === "response" && !responseSources.has(block)) {
			responseSources.set(block, { messageId: message.id, partIndex: index });
		}
	}
	return parsed;
};

/** Returns the source that forkTagResponseSources gave the block. */
export const getForkResponseSource = (
	block: RenderBlock,
): ForkResponseSource | undefined => responseSources.get(block);

/**
 * Reports whether the reply that a comment quotes is loaded, with a text part
 * at the comment's part index.
 */
export const isForkQuoteSourceLoaded = (
	entries: readonly Pick<ParsedMessageEntry, "message">[],
	comment: ChatInlineCommentPayload,
): boolean =>
	entries.some(
		({ message }) =>
			message.id === comment.source_message_id &&
			message.role === "assistant" &&
			message.content?.[comment.source_part_index]?.type === "text",
	);

const unrenderedElements = new Set(["script", "style", "template"]);

/**
 * Appends the text nodes that node renders, in order. It enters open shadow
 * roots, such as the one of a fenced code block's viewer, and slots.
 */
const collectRenderedText = (node: Node, nodes: Text[]) => {
	if (node instanceof Text) {
		nodes.push(node);
		return;
	}
	let children: ArrayLike<Node> = node.childNodes;
	if (node instanceof Element) {
		if (unrenderedElements.has(node.localName)) {
			return;
		}
		if (node instanceof HTMLSlotElement) {
			const assigned = node.assignedNodes();
			children = assigned.length > 0 ? assigned : node.childNodes;
		} else if (node.shadowRoot) {
			children = node.shadowRoot.childNodes;
		}
	}
	for (const child of Array.from(children)) {
		collectRenderedText(child, nodes);
	}
};

/**
 * Returns the text nodes that root renders, split into runs where the text
 * moves to another DOM root, such as a code block's shadow root. A range
 * can't span two roots, so a quote matches only within a run.
 */
const collectRenderedRuns = (root: Node): Text[][] => {
	const nodes: Text[] = [];
	collectRenderedText(root, nodes);
	const runs: Text[][] = [];
	let runRoot: Node | undefined;
	for (const node of nodes) {
		const nodeRoot = node.getRootNode();
		if (nodeRoot !== runRoot) {
			runs.push([]);
			runRoot = nodeRoot;
		}
		runs.at(-1)?.push(node);
	}
	return runs;
};

/**
 * Finds the occurrence-th match of quote, counting from 1 and counting
 * overlapping matches, in the text that root renders, and returns its range.
 * The count goes through the runs of collectRenderedRuns in order, so a
 * quote across a code block's edge matches nothing.
 */
export const findForkQuoteRange = (
	root: Node,
	quote: string,
	occurrence: number,
): Range | undefined => {
	if (!quote || occurrence < 1) {
		return undefined;
	}
	let seen = 0;
	for (const nodes of collectRenderedRuns(root)) {
		const text = runText(nodes);
		for (const start of matchStarts(text, quote)) {
			seen++;
			if (seen === occurrence) {
				return rangeInRun(nodes, start, start + quote.length);
			}
		}
	}
	return undefined;
};

const runText = (nodes: readonly Text[]) =>
	nodes.map((node) => node.data).join("");

/** Yields where quote starts in text, overlapping matches included. */
function* matchStarts(text: string, quote: string) {
	for (
		let start = text.indexOf(quote);
		start >= 0;
		start = text.indexOf(quote, start + 1)
	) {
		yield start;
	}
}

/** An inline comment's reference to a quote, without the comment. */
export type ForkQuoteCandidate = Omit<ChatInlineCommentPayload, "comment">;

const parentInComposedTree = (node: Node): Node | null =>
	node instanceof ShadowRoot ? node.host : node.parentNode;

/** Returns the response block marker that holds node, across shadow roots. */
const sourceMarker = (node: Node): HTMLElement | undefined => {
	for (let n: Node | null = node; n; n = parentInComposedTree(n)) {
		if (n instanceof HTMLElement && n.dataset.forkSourceMessage !== undefined) {
			return n;
		}
	}
	return undefined;
};

/** Returns node, or its ancestor across shadow roots, that lies in root. */
const nodeInRoot = (node: Node, root: Node): Node | undefined => {
	for (let n: Node | null = node; n; n = parentInComposedTree(n)) {
		if (n.getRootNode() === root) {
			return n;
		}
	}
	return undefined;
};

/**
 * Returns whether range holds some of a text node's characters, or all of
 * an element such as a code block's shadow host. A triple click ends its
 * range at the start of the next block, which holds none of it.
 */
const rangeHolds = (range: Range, node: Node) => {
	const span = document.createRange();
	if (node instanceof Text) {
		span.selectNodeContents(node);
		return (
			range.compareBoundaryPoints(Range.END_TO_START, span) < 0 &&
			range.compareBoundaryPoints(Range.START_TO_END, span) > 0
		);
	}
	span.selectNode(node);
	return (
		range.compareBoundaryPoints(Range.START_TO_START, span) <= 0 &&
		range.compareBoundaryPoints(Range.END_TO_END, span) >= 0
	);
};

/**
 * Returns where a boundary point falls in the joined text of a run, or
 * undefined when the point is in another DOM root.
 */
const offsetInRun = (
	nodes: readonly Text[],
	container: Node,
	offset: number,
): number | undefined => {
	if (nodes[0]?.getRootNode() !== container.getRootNode()) {
		return undefined;
	}
	const point = document.createRange();
	point.setStart(container, offset);
	let before = 0;
	for (const node of nodes) {
		if (node === container) {
			return before + offset;
		}
		if (point.comparePoint(node, 0) >= 0) {
			return before;
		}
		before += node.data.length;
	}
	return before;
};

type BoundaryPoint = { container: Node; offset: number };

/** Reports whether a text node shows, such as not a hidden line number. */
const isDisplayed = (node: Text) => {
	for (let el = node.parentElement; el; el = el.parentElement) {
		if (getComputedStyle(el).display === "none") {
			return false;
		}
	}
	return true;
};

/**
 * Moves a boundary point in a code block's shadow root to the edge of its
 * host in base, when the range holds none of the block's shown text on that
 * point's side. A triple click before a code block ends at the start of
 * the block's first line, after its hidden line number. It returns
 * undefined when the range holds some of the block's text there.
 */
const pointInBase = (
	point: BoundaryPoint,
	side: "start" | "end",
	base: Node,
	runs: readonly (readonly Text[])[],
): BoundaryPoint | undefined => {
	const root = point.container.getRootNode();
	if (root === base) {
		return point;
	}
	if (!(root instanceof ShadowRoot) || root.host.getRootNode() !== base) {
		return undefined;
	}
	const part = document.createRange();
	if (side === "start") {
		part.setStart(point.container, point.offset);
		part.setEnd(root, root.childNodes.length);
	} else {
		part.setStart(root, 0);
		part.setEnd(point.container, point.offset);
	}
	const holdsText = runs.some((run) =>
		run.some((node) => {
			const inRoot = nodeInRoot(node, root);
			return (
				inRoot !== undefined && rangeHolds(part, inRoot) && isDisplayed(node)
			);
		}),
	);
	const parent = root.host.parentNode;
	if (holdsText || !parent) {
		return undefined;
	}
	const index = Array.from(parent.childNodes).indexOf(root.host);
	return { container: parent, offset: side === "start" ? index + 1 : index };
};

/**
 * Returns the range's points in one DOM root. Points in different roots
 * move to base when they hold no text of their code block.
 */
const pointsInOneRoot = (
	range: AbstractRange,
	base: Node,
	runs: readonly (readonly Text[])[],
): AbstractRange | undefined => {
	if (range.startContainer.getRootNode() === range.endContainer.getRootNode()) {
		return range;
	}
	const start = pointInBase(
		{ container: range.startContainer, offset: range.startOffset },
		"start",
		base,
		runs,
	);
	const end = pointInBase(
		{ container: range.endContainer, offset: range.endOffset },
		"end",
		base,
		runs,
	);
	if (!start || !end) {
		return undefined;
	}
	return new StaticRange({
		startContainer: start.container,
		startOffset: start.offset,
		endContainer: end.container,
		endOffset: end.offset,
	});
};

/**
 * Returns the quote that range selects in a reply's response block, with
 * the occurrence that findForkQuoteRange counts for it. It returns
 * undefined when the range leaves the block, crosses into or passes through
 * another DOM root such as a code block, or selects only whitespace.
 */
export const forkQuoteFromRange = (
	source: AbstractRange,
): ForkQuoteCandidate | undefined => {
	const marker = sourceMarker(source.startContainer);
	if (!marker || sourceMarker(source.endContainer) !== marker) {
		return undefined;
	}
	const runs = collectRenderedRuns(marker);
	const range = pointsInOneRoot(source, marker.getRootNode(), runs);
	if (!range) {
		return undefined;
	}
	const runIndex = runs.findIndex((nodes) => {
		const start = offsetInRun(nodes, range.startContainer, range.startOffset);
		return start !== undefined && start < runText(nodes).length;
	});
	const nodes = runs[runIndex];
	if (!nodes) {
		return undefined;
	}
	const text = runText(nodes);
	const start = offsetInRun(nodes, range.startContainer, range.startOffset);
	const end = offsetInRun(nodes, range.endContainer, range.endOffset);
	if (start === undefined || end === undefined) {
		return undefined;
	}
	// Both points are in the run's root, so a live range can hold them. A
	// selection that holds text of another run, or a whole code block
	// between its points, reaches past this run.
	const root = range.startContainer.getRootNode();
	const live = document.createRange();
	live.setStart(range.startContainer, range.startOffset);
	live.setEnd(range.endContainer, range.endOffset);
	const reachesPastRun = runs.some(
		(run, index) =>
			index !== runIndex &&
			run.some((node) => {
				const inRoot = nodeInRoot(node, root);
				return inRoot !== undefined && rangeHolds(live, inRoot);
			}),
	);
	const selected = text.slice(start, end);
	const quote = selected.trim();
	if (!quote || reachesPastRun) {
		return undefined;
	}
	const quoteStart = start + selected.indexOf(quote);
	let occurrence = 0;
	for (const run of runs.slice(0, runIndex)) {
		occurrence += Array.from(matchStarts(runText(run), quote)).length;
	}
	for (const matchStart of matchStarts(text, quote)) {
		if (matchStart > quoteStart) {
			break;
		}
		occurrence++;
	}
	return {
		source_message_id: Number(marker.dataset.forkSourceMessage),
		source_part_index: Number(marker.dataset.forkSourcePart),
		quote,
		occurrence,
	};
};

const collectShadowRoots = (node: Node, roots: ShadowRoot[]) => {
	if (node instanceof Element && node.shadowRoot) {
		roots.push(node.shadowRoot);
		collectShadowRoots(node.shadowRoot, roots);
	}
	for (const child of Array.from(node.childNodes)) {
		collectShadowRoots(child, roots);
	}
};

/**
 * Returns the quote of the selection, when it lies in one response block.
 * Where the browser has getComposedRanges, a selection in a code block's
 * shadow root maps to the text selected there, not to the whole block.
 */
export const forkQuoteFromSelection = (
	selection: Selection,
): ForkQuoteCandidate | undefined => {
	if (selection.rangeCount === 0 || selection.isCollapsed) {
		return undefined;
	}
	const range = selection.getRangeAt(0);
	const marker = sourceMarker(range.commonAncestorContainer);
	if (!marker) {
		return undefined;
	}
	if (typeof selection.getComposedRanges === "function") {
		const shadowRoots: ShadowRoot[] = [];
		collectShadowRoots(marker, shadowRoots);
		const [composed] = selection.getComposedRanges({ shadowRoots });
		if (composed) {
			return forkQuoteFromRange(composed);
		}
	}
	return forkQuoteFromRange(range);
};

/** Returns the range from start to end of the joined text of nodes. */
const rangeInRun = (
	nodes: readonly Text[],
	start: number,
	end: number,
): Range | undefined => {
	const range = document.createRange();
	let offset = 0;
	let startSet = false;
	for (const node of nodes) {
		const next = offset + node.data.length;
		if (!startSet && start < next) {
			range.setStart(node, start - offset);
			startSet = true;
		}
		if (startSet && end <= next) {
			range.setEnd(node, end - offset);
			return range;
		}
		offset = next;
	}
	return undefined;
};
