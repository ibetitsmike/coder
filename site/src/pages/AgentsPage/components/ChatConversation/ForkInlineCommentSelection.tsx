// This file is fork code: it offers a comment on text selected in an
// assistant reply, for the inline comments of the fork-versioned-parts
// experiment, as docs/fork/versioned-message-parts.md describes. Upstream
// files only render it.

import { MessageSquarePlusIcon } from "lucide-react";
import type React from "react";
import { useEffect, useRef, useState } from "react";
import { Button } from "#/components/Button/Button";
import {
	Popover,
	PopoverAnchor,
	PopoverContent,
} from "#/components/Popover/Popover";
import { useForkExperiment } from "../ChatElements/tools/forkToolUtils";
import type { ChatMessageInputRef } from "../ChatMessageInput/ChatMessageInput";
import { InlinePromptInput } from "../DiffViewer/CommentableDiffViewer";
import {
	type ForkQuoteCandidate,
	forkQuoteFromSelection,
} from "./forkInlineComments";

type SelectionAnchor = {
	getBoundingClientRect: () => DOMRect;
	/** Lets the popover follow the scroller that holds the selection. */
	contextElement?: Element;
};

type Draft = { candidate: ForkQuoteCandidate; anchor: SelectionAnchor };

const draftFromSelection = (): Draft | null => {
	const selection = document.getSelection();
	const candidate = selection ? forkQuoteFromSelection(selection) : undefined;
	if (!selection || !candidate) {
		return null;
	}
	const range = selection.getRangeAt(0).cloneRange();
	return {
		candidate,
		anchor: {
			getBoundingClientRect: () => range.getBoundingClientRect(),
			contextElement: range.startContainer.parentElement ?? undefined,
		},
	};
};

/**
 * Shows a Comment button under text selected in an assistant reply, by
 * pointer or touch, and adds the comment the user writes to the composer.
 */
export const ForkInlineCommentSelection: React.FC<{
	chatInputRef: React.RefObject<Pick<
		ChatMessageInputRef,
		"addInlineComment"
	> | null>;
	isReadOnly?: boolean;
}> = ({ chatInputRef, isReadOnly = false }) => {
	const isEnabled = useForkExperiment("fork-versioned-parts") && !isReadOnly;
	const [draft, setDraft] = useState<Draft | null>(null);
	const [isWriting, setIsWriting] = useState(false);
	// Read in the listener: focusing the form changes the selection before
	// React renders.
	const isWritingRef = useRef(false);
	// The frame that will read the selection, or 0.
	const frameRef = useRef(0);
	const cancelFrame = () => {
		cancelAnimationFrame(frameRef.current);
		frameRef.current = 0;
	};

	// The browser owns the selection, so follow it, once a frame while a
	// drag changes it.
	useEffect(() => {
		if (!isEnabled) {
			return;
		}
		const onSelectionChange = () => {
			if (isWritingRef.current || frameRef.current) {
				return;
			}
			frameRef.current = requestAnimationFrame(() => {
				frameRef.current = 0;
				setDraft(draftFromSelection());
			});
		};
		document.addEventListener("selectionchange", onSelectionChange);
		return () => {
			cancelAnimationFrame(frameRef.current);
			frameRef.current = 0;
			document.removeEventListener("selectionchange", onSelectionChange);
		};
	}, [isEnabled]);

	const startWriting = () => {
		// The press can land before the frame that reads the selection, or
		// before the browser reports the change, so read it now.
		if (!isWritingRef.current) {
			cancelFrame();
			const latest = draftFromSelection();
			const selection = document.getSelection();
			// A tap can collapse the selection first, so keep the earlier quote
			// then, but not when the selection moved to text it cannot quote.
			if (!latest && selection && !selection.isCollapsed) {
				setDraft(null);
				return;
			}
			if (latest) {
				setDraft(latest);
			}
		}
		isWritingRef.current = true;
		setIsWriting(true);
	};
	const close = () => {
		cancelFrame();
		isWritingRef.current = false;
		setIsWriting(false);
		setDraft(null);
	};

	if (!isEnabled || !draft) {
		return null;
	}
	return (
		<Popover open onOpenChange={(open) => !open && close()}>
			<PopoverAnchor virtualRef={{ current: draft.anchor }} />
			<PopoverContent
				side="bottom"
				align="start"
				className={isWriting ? "w-80 p-0" : "w-auto p-1"}
				onOpenAutoFocus={(event) => event.preventDefault()}
				onCloseAutoFocus={(event) => event.preventDefault()}
			>
				{isWriting ? (
					<InlinePromptInput
						onSubmit={(comment) => {
							chatInputRef.current?.addInlineComment({
								...draft.candidate,
								comment,
							});
							document.getSelection()?.removeAllRanges();
							close();
						}}
						onCancel={close}
					/>
				) : (
					<Button
						size="sm"
						variant="subtle"
						// A tap can clear the selection before the click, so
						// keep the quote from the start of the press.
						onPointerDown={startWriting}
						onMouseDown={(event) => event.preventDefault()}
						onClick={startWriting}
					>
						<MessageSquarePlusIcon />
						Comment
					</Button>
				)}
			</PopoverContent>
		</Popover>
	);
};
