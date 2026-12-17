// This file is fork code: it marks the replies that inline comments of the
// fork-versioned-parts experiment quote, and renders each comment next to
// its quote with a jump to it, as docs/fork/versioned-message-parts.md
// describes. Upstream files only call into it.

import type React from "react";
import { createContext, useContext } from "react";
import type { ChatInlineCommentPayload } from "#/api/typesGenerated";
import { Button } from "#/components/Button/Button";
import type { MessageScrollerScrollOptions } from "#/vendor/message-scroller";
import { useForkExperiment } from "../ChatElements/tools/forkToolUtils";
import {
	findForkQuoteRange,
	getForkResponseSource,
	isForkQuoteSourceLoaded,
} from "./forkInlineComments";
import type { ParsedMessageEntry, RenderBlock } from "./types";

type ScrollToMessage = (
	messageId: string,
	options?: MessageScrollerScrollOptions,
) => boolean;

type ForkInlineCommentSourcesValue = {
	entries: readonly Pick<ParsedMessageEntry, "message">[];
	scrollToMessage: ScrollToMessage | undefined;
};

const ForkInlineCommentSourcesContext = createContext<
	ForkInlineCommentSourcesValue | undefined
>(undefined);

/** Gives inline comments the loaded messages and the timeline's scroller. */
export const ForkInlineCommentSourcesProvider: React.FC<
	React.PropsWithChildren<ForkInlineCommentSourcesValue>
> = ({ entries, scrollToMessage, children }) => (
	<ForkInlineCommentSourcesContext.Provider
		value={{ entries, scrollToMessage }}
	>
		{children}
	</ForkInlineCommentSourcesContext.Provider>
);

/**
 * Marks the element of a reply's response block with the message and part
 * that it renders, so a comment can find its quote.
 */
export const ForkResponseSource: React.FC<
	React.PropsWithChildren<{ block: RenderBlock }>
> = ({ block, children }) => {
	const isEnabled = useForkExperiment("fork-versioned-parts");
	const source = isEnabled ? getForkResponseSource(block) : undefined;
	if (!source) {
		return children;
	}
	return (
		<div
			className="contents"
			data-fork-source-message={source.messageId}
			data-fork-source-part={source.partIndex}
		>
			{children}
		</div>
	);
};

/**
 * Scrolls to the reply that a comment quotes and selects the quote. It lands
 * on the reply without a selection when the reply no longer renders that
 * occurrence.
 */
const jumpToForkQuote = (
	scrollToMessage: ScrollToMessage,
	comment: ChatInlineCommentPayload,
) => {
	const source = document.querySelector(
		`[data-fork-source-message="${comment.source_message_id}"][data-fork-source-part="${comment.source_part_index}"]`,
	);
	const row =
		source?.closest("[data-message-id]")?.getAttribute("data-message-id") ??
		`message:${comment.source_message_id}`;
	scrollToMessage(row, { align: "start", behavior: "smooth" });
	const range = source
		? findForkQuoteRange(source, comment.quote, comment.occurrence)
		: undefined;
	const selection = window.getSelection();
	if (range && selection) {
		selection.removeAllRanges();
		selection.addRange(range);
	}
};

/** Renders each comment after its quote, in the order the user sent them. */
export const ForkInlineCommentList: React.FC<{
	comments: readonly ChatInlineCommentPayload[];
}> = ({ comments }) => {
	const sources = useContext(ForkInlineCommentSourcesContext);
	return (
		<div className="flex flex-col gap-2">
			{comments.map((comment, index) => {
				const scrollToMessage = sources?.scrollToMessage;
				const canJump =
					scrollToMessage !== undefined &&
					isForkQuoteSourceLoaded(sources?.entries ?? [], comment);
				return (
					<div key={index} className="flex flex-col items-start gap-1">
						<blockquote className="m-0 whitespace-pre-wrap border-0 border-l-2 border-solid border-border-default pl-2 text-content-secondary">
							{comment.quote}
						</blockquote>
						<p className="m-0 whitespace-pre-wrap">{comment.comment}</p>
						{canJump && (
							<Button
								size="xs"
								variant="outline"
								onClick={() => jumpToForkQuote(scrollToMessage, comment)}
							>
								Go to quote
							</Button>
						)}
					</div>
				);
			})}
		</div>
	);
};
