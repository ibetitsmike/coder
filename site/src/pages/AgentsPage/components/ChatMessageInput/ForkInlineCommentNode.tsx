// This file is fork code: it holds an inline comment of the
// fork-versioned-parts experiment in the composer until the user sends it, as
// docs/fork/versioned-message-parts.md describes. Upstream files only call
// into it.

import { useLexicalComposerContext } from "@lexical/react/LexicalComposerContext";
import { useLexicalNodeSelection } from "@lexical/react/useLexicalNodeSelection";
import { cn } from "cn";
import {
	$createLineBreakNode,
	$createParagraphNode,
	$createTextNode,
	$getNodeByKey,
	$getRoot,
	$isParagraphNode,
	DecoratorNode,
	type LexicalEditor,
	type LexicalNode,
	type NodeKey,
	type SerializedLexicalNode,
	type Spread,
} from "lexical";
import { MessageSquareQuoteIcon } from "lucide-react";
import { useContext, useEffect } from "react";
import type {
	ChatInlineCommentPayload,
	ChatMessagePart,
} from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { useForkExperiment } from "../ChatElements/tools/forkToolUtils";
import { decodeForkInlineComment } from "../ChatElements/tools/forkVersionedParts";
import {
	ChipRemoveButton,
	fileReferenceChipVariants,
} from "./FileReferenceChip";
import { useFileReferenceSpacing } from "./FileReferenceNode";

type SerializedForkInlineCommentNode = Spread<
	{ comment: ChatInlineCommentPayload },
	SerializedLexicalNode
>;

/** A comment on a quote of a reply, which sends as an inline-comment part. */
export class ForkInlineCommentNode extends DecoratorNode<React.ReactNode> {
	__comment: ChatInlineCommentPayload;

	static getType(): string {
		return "fork-inline-comment";
	}

	static clone(node: ForkInlineCommentNode): ForkInlineCommentNode {
		return new ForkInlineCommentNode(node.__comment, node.__key);
	}

	constructor(comment: ChatInlineCommentPayload, key?: NodeKey) {
		super(key);
		this.__comment = comment;
	}

	createDOM(): HTMLElement {
		const span = document.createElement("span");
		span.className = "inline select-none";
		return span;
	}

	updateDOM(): boolean {
		return false;
	}

	exportJSON(): SerializedForkInlineCommentNode {
		return { type: "fork-inline-comment", version: 1, comment: this.__comment };
	}

	static importJSON(
		json: SerializedForkInlineCommentNode,
	): ForkInlineCommentNode {
		return new ForkInlineCommentNode(json.comment);
	}

	getTextContent(): string {
		return "";
	}

	isInline(): boolean {
		return true;
	}

	// Arrow keys step over the chip, as over a skill chip.
	isKeyboardSelectable(): boolean {
		return false;
	}

	decorate(editor: LexicalEditor): React.ReactNode {
		return (
			<ForkInlineCommentChip
				editor={editor}
				nodeKey={this.__key}
				comment={this.__comment}
			/>
		);
	}
}

const ForkInlineCommentChip: React.FC<{
	editor: LexicalEditor;
	nodeKey: NodeKey;
	comment: ChatInlineCommentPayload;
}> = ({ editor, nodeKey, comment }) => {
	const [isSelected] = useLexicalNodeSelection(nodeKey);
	const spacing = useFileReferenceSpacing(editor, nodeKey);
	const handleRemove = () => {
		editor.update(() => {
			$getNodeByKey(nodeKey)?.remove();
		});
		editor.getRootElement()?.focus({ preventScroll: true });
	};
	return (
		<span
			className={cn(
				fileReferenceChipVariants({ editable: true, selected: isSelected }),
				spacing.before && "ml-1",
				spacing.after && "mr-1",
			)}
			contentEditable={false}
			title={`${comment.quote}\n\n${comment.comment}`}
		>
			<MessageSquareQuoteIcon className="ml-0.5 size-icon-xs shrink-0 text-content-secondary" />
			<span className="min-w-0 truncate">{comment.comment}</span>
			<ChipRemoveButton label="Remove comment" onRemove={handleRemove} />
		</span>
	);
};

/**
 * Adds a comment chip after the comments that lead the first paragraph, so
 * the chips show in the order the message sends them.
 */
export function $insertForkInlineComment(comment: ChatInlineCommentPayload) {
	const root = $getRoot();
	const firstBlock = root.getFirstChild();
	const paragraph = $isParagraphNode(firstBlock)
		? firstBlock
		: $createParagraphNode();
	if (paragraph !== firstBlock) {
		if (firstBlock) {
			firstBlock.insertBefore(paragraph);
		} else {
			root.append(paragraph);
		}
	}
	const chip = new ForkInlineCommentNode(comment);
	let last: LexicalNode | null = null;
	for (const node of paragraph.getChildren()) {
		if (!(node instanceof ForkInlineCommentNode)) {
			break;
		}
		last = node;
	}
	const first = paragraph.getFirstChild();
	if (last) {
		last.insertAfter(chip);
	} else if (first) {
		first.insertBefore(chip);
	} else {
		paragraph.append(chip);
	}
}

/**
 * With the experiment off, turns each comment chip, such as one of a draft
 * saved while it was on, into plain text the user can see and send: the quote
 * as a Markdown block quote, then the comment. DashboardProvider renders its
 * children only once the experiment list has loaded, so without a dashboard
 * the list is unknown and the chips stay.
 */
export const ForkInlineCommentTextPlugin: React.FC = () => {
	const [editor] = useLexicalComposerContext();
	const hasExperiments = useContext(DashboardContext) !== undefined;
	const enabled = useForkExperiment("fork-versioned-parts");
	useEffect(() => {
		if (enabled || !hasExperiments) {
			return;
		}
		return editor.registerNodeTransform(ForkInlineCommentNode, (node) => {
			const { quote, comment } = node.__comment;
			const lines = [...quote.split("\n").map((line) => `> ${line}`), ""];
			lines.push(...comment.split("\n"));
			if (node.getNextSibling()) {
				lines.push("", "");
			}
			lines.forEach((line, index) => {
				if (index > 0) {
					node.insertBefore($createLineBreakNode());
				}
				if (line) {
					node.insertBefore($createTextNode(line));
				}
			});
			node.remove();
		});
	}, [editor, enabled, hasExperiments]);
	return null;
};

/** Returns a chip for a sent inline-comment part, so an edit keeps it. */
export const $forkInlineCommentNodeFromPart = (
	part: ChatMessagePart,
): ForkInlineCommentNode | undefined => {
	const comment =
		part.type === "text" ? decodeForkInlineComment(part) : undefined;
	return comment ? new ForkInlineCommentNode(comment) : undefined;
};
