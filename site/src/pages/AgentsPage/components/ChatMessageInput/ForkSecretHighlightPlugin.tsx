// This file is fork code: the fork-secret-warnings editor highlight, so
// ChatMessageInput.tsx, an upstream file, needs one line. It paints the
// places that look like credentials with the CSS Custom Highlight API, which
// styles ranges of the editor's own text without changing the editor state,
// the DOM or what the composer sends.

import { useLexicalComposerContext } from "@lexical/react/LexicalComposerContext";
import {
	$getRoot,
	$isElementNode,
	$isTextNode,
	type LexicalEditor,
} from "lexical";
import { useEffect } from "react";
import { useForkSecretWarningsEnabled } from "../../hooks/useForkSecretGuards";
import {
	forkSecretOverlaps,
	scanForkSecrets,
} from "../../utils/forkSecretScan";
import "./forkSecretHighlight.css";

export const forkSecretHighlightName = "fork-secret-warning";

type TextSegment = {
	/** Key of the text node, or null for text with no DOM text node. */
	key: string | null;
	start: number;
	end: number;
};

/**
 * The editor's plain text as root.getTextContent() builds it, with the
 * offsets of each text node in it.
 */
const $readSegments = () => {
	let text = "";
	const segments: TextSegment[] = [];
	const children = $getRoot().getChildren();
	children.forEach((block, index) => {
		const nodes = $isElementNode(block) ? block.getChildren() : [block];
		for (const node of nodes) {
			const value = node.getTextContent();
			segments.push({
				key: $isTextNode(node) ? node.getKey() : null,
				start: text.length,
				end: text.length + value.length,
			});
			text += value;
		}
		if (index < children.length - 1) {
			text += "\n\n";
		}
	});
	return { text, segments };
};

const textNodeOf = (element: HTMLElement | null): Text | null => {
	if (!element) {
		return null;
	}
	const walker = document.createTreeWalker(element, NodeFilter.SHOW_TEXT);
	const node = walker.nextNode();
	return node instanceof Text ? node : null;
};

const secretRanges = (editor: LexicalEditor): Range[] => {
	const { text, segments } = editor.getEditorState().read($readSegments);
	const ranges: Range[] = [];
	const overlaps = forkSecretOverlaps(scanForkSecrets(text), segments);
	for (const { span, start, end } of overlaps) {
		if (span.key === null) {
			continue;
		}
		const textNode = textNodeOf(editor.getElementByKey(span.key));
		if (!textNode) {
			continue;
		}
		const range = document.createRange();
		range.setStart(textNode, start - span.start);
		range.setEnd(textNode, end - span.start);
		ranges.push(range);
	}
	return ranges;
};

const canHighlight = () =>
	typeof CSS !== "undefined" &&
	"highlights" in CSS &&
	typeof Highlight !== "undefined";

// Every composer on the page adds its ranges to one shared highlight.
const ownRanges = new Map<LexicalEditor, Range[]>();

const paint = () => {
	const ranges = [...ownRanges.values()].flat();
	if (ranges.length === 0) {
		CSS.highlights.delete(forkSecretHighlightName);
		return;
	}
	// Add the ranges one by one: spreading a large paste's ranges as
	// arguments can exceed the engine's argument limit.
	const highlight = new Highlight();
	for (const range of ranges) {
		highlight.add(range);
	}
	CSS.highlights.set(forkSecretHighlightName, highlight);
};

/** Highlights text that looks like a credential in the composer editor. */
export const ForkSecretHighlightPlugin: React.FC = () => {
	const [editor] = useLexicalComposerContext();
	const enabled = useForkSecretWarningsEnabled();

	useEffect(() => {
		if (!enabled || !canHighlight()) {
			return;
		}
		const update = () => {
			const ranges = secretRanges(editor);
			if (ranges.length === 0 && !ownRanges.has(editor)) {
				return;
			}
			if (ranges.length === 0) {
				ownRanges.delete(editor);
			} else {
				ownRanges.set(editor, ranges);
			}
			paint();
		};
		update();
		const unregister = editor.registerUpdateListener(update);
		return () => {
			unregister();
			if (ownRanges.delete(editor)) {
				paint();
			}
		};
	}, [editor, enabled]);

	return null;
};
