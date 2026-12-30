// This file is fork code: the fork-secret-warnings composer warning.
// Upstream's AgentChatInput.tsx calls useForkSecretWarning, asks it before it
// sends, and renders ForkSecretWarning once in the composer.

import { TriangleAlertIcon } from "lucide-react";
import type React from "react";
import { useRef, useState } from "react";
import type { ChatBusyBehavior } from "#/api/typesGenerated";
import { Button } from "#/components/Button/Button";
import {
	forkInlineCommentText,
	forkSecretReviewText,
	useForkSecretWarningsEnabled,
} from "../hooks/useForkSecretGuards";
import {
	forkSecretLabels,
	hasForkSecret,
	scanForkSecrets,
} from "../utils/forkSecretScan";
import type { ChatMessageInputRef } from "./ChatMessageInput/ChatMessageInput";

type HeldSend = {
	/** The trimmed text and inline comments the user reviews. */
	text: string;
	busyBehavior?: ChatBusyBehavior;
};

type ForkSecretWarningState = {
	/** The kinds of credentials the message seems to hold, never values. */
	labels: readonly string[];
	/** Whether the editor text, which the editor highlights, holds one. */
	inText: boolean;
	/** Whether an inline comment, which has no highlight, holds one. */
	inComment: boolean;
	/** The send waiting for Edit or Send anyway, if any. */
	held: HeldSend | null;
	/**
	 * Rescans the text and the inline comments of the serialized editor state
	 * after every editor change. An edit of either drops a held send.
	 */
	onContentChange: (content: string, editorState?: string) => void;
	/**
	 * Returns true and holds the send when the editor's text or an inline
	 * comment looks like it holds a credential and the user has not chosen
	 * Send anyway for exactly them.
	 */
	holdsSend: (
		editor: Pick<ChatMessageInputRef, "getValue" | "getEditorState"> | null,
		busyBehavior?: ChatBusyBehavior,
	) => boolean;
	/** Drops the held send without sending. */
	release: () => void;
	/** Sends the held text once through submit, skipping the warning. */
	sendAnyway: (submit: (busyBehavior?: ChatBusyBehavior) => void) => void;
};

const sameLabels = (a: readonly string[], b: readonly string[]) =>
	a.length === b.length && a.every((label, i) => label === b[i]);

export const useForkSecretWarning = (): ForkSecretWarningState => {
	const enabled = useForkSecretWarningsEnabled();
	const [labels, setLabels] = useState<readonly string[]>([]);
	const [inText, setInText] = useState(false);
	const [inComment, setInComment] = useState(false);
	const [held, setHeld] = useState<HeldSend | null>(null);
	// Set only while sendAnyway runs submit, so the override covers that one
	// send of the reviewed text and nothing typed or sent later.
	const approvedTextRef = useRef<string | null>(null);

	const onContentChange = (content: string, editorState?: string) => {
		if (!enabled) {
			return;
		}
		const review = forkSecretReviewText(content, editorState);
		const next = forkSecretLabels(scanForkSecrets(review));
		setLabels((prev) => (sameLabels(prev, next) ? prev : next));
		setInText(hasForkSecret(content));
		setInComment(hasForkSecret(forkInlineCommentText(editorState)));
		setHeld((prev) => (prev && prev.text !== review ? null : prev));
	};

	const holdsSend = (
		editor: Pick<ChatMessageInputRef, "getValue" | "getEditorState"> | null,
		busyBehavior?: ChatBusyBehavior,
	) => {
		const review = forkSecretReviewText(
			editor?.getValue() ?? "",
			editor?.getEditorState(),
		);
		if (
			!enabled ||
			approvedTextRef.current === review ||
			!hasForkSecret(review)
		) {
			return false;
		}
		setHeld({ text: review, busyBehavior });
		return true;
	};

	const sendAnyway = (submit: (busyBehavior?: ChatBusyBehavior) => void) => {
		if (!held) {
			return;
		}
		setHeld(null);
		approvedTextRef.current = held.text;
		try {
			submit(held.busyBehavior);
		} catch (error) {
			approvedTextRef.current = null;
			throw error;
		}
		approvedTextRef.current = null;
	};

	return {
		labels: enabled ? labels : [],
		inText: enabled && inText,
		inComment: enabled && inComment,
		held: enabled ? held : null,
		onContentChange,
		holdsSend,
		release: () => setHeld(null),
		sendAnyway,
	};
};

type ForkSecretWarningProps = {
	warning: ForkSecretWarningState;
	/** The composer's send, run once by Send anyway. */
	onSend: (busyBehavior?: ChatBusyBehavior) => void;
	/** Puts the cursor back in the editor after Edit. */
	onEdit: () => void;
};

/**
 * Names the kinds of credentials the message seems to hold, and holds a send
 * until the user picks Edit or Send anyway. It never shows the values; the
 * editor highlights them in place.
 */
export const ForkSecretWarning: React.FC<ForkSecretWarningProps> = ({
	warning,
	onSend,
	onEdit,
}) => {
	if (warning.labels.length === 0 && !warning.held) {
		return null;
	}
	const kinds = warning.labels.join(", ");
	const where =
		warning.inComment && warning.inText
			? "It is highlighted below or in an inline comment, and is"
			: warning.inComment
				? "It is in an inline comment and is"
				: "It is highlighted below and is";
	return (
		<div
			role="status"
			className="flex items-start gap-1.5 border-b border-border/70 px-3 py-1.5 text-xs text-content-warning"
		>
			<TriangleAlertIcon className="mt-px size-3.5 shrink-0" />
			<span className="flex-1">
				{warning.held
					? `This message looks like it contains a credential${kinds ? ` (${kinds})` : ""}. Edit it, or send it anyway.`
					: `This message looks like it contains a credential (${kinds}). ${where} not saved as a draft.`}
			</span>
			{warning.held && (
				<>
					<Button
						type="button"
						variant="outline"
						size="xs"
						className="shrink-0"
						onClick={() => {
							warning.release();
							onEdit();
						}}
					>
						Edit
					</Button>
					<Button
						type="button"
						variant="subtle"
						size="xs"
						className="shrink-0"
						onClick={() => warning.sendAnyway(onSend)}
					>
						Send anyway
					</Button>
				</>
			)}
		</div>
	);
};
