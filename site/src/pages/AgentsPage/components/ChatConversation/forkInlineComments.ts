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
		const text = nodes.map((node) => node.data).join("");
		for (
			let start = text.indexOf(quote);
			start >= 0;
			start = text.indexOf(quote, start + 1)
		) {
			seen++;
			if (seen === occurrence) {
				return rangeInRun(nodes, start, start + quote.length);
			}
		}
	}
	return undefined;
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
