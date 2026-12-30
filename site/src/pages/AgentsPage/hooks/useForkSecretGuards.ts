// This file is fork code: the fork-secret-warnings checks that run before
// chat text leaves the editor. Upstream files call these hooks with one line
// each. Every check runs in the browser and returns a boolean, so no matched
// value reaches storage, logs, telemetry or the network through them.

import { useForkExperiment } from "../components/ChatElements/tools/forkToolUtils";
import { ForkInlineCommentNode } from "../components/ChatMessageInput/ForkInlineCommentNode";
import { parseStoredDraft } from "../utils/draftStorage";
import { hasForkSecret } from "../utils/forkSecretScan";

export const useForkSecretWarningsEnabled = (): boolean =>
	useForkExperiment("fork-secret-warnings");

// Reads one field of a parsed JSON value, or undefined.
const field = (value: unknown, key: string): unknown =>
	typeof value === "object" && value !== null
		? Object.getOwnPropertyDescriptor(value, key)?.value
		: undefined;

const collectInlineComments = (node: unknown, out: string[]) => {
	const comment = field(node, "comment");
	if (field(node, "type") === ForkInlineCommentNode.getType()) {
		for (const value of [field(comment, "quote"), field(comment, "comment")]) {
			if (typeof value === "string" && value.trim()) {
				out.push(value.trim());
			}
		}
	}
	const children = field(node, "children");
	if (Array.isArray(children)) {
		for (const child of children) {
			collectInlineComments(child, out);
		}
	}
};

/**
 * The quote and note of every inline comment chip in a serialized editor
 * state, in document order, split by blank lines. Chips have no editor text, so
 * the plain text checks miss them. File reference chips are not read: they
 * hold file content, not text the user wrote.
 */
export const forkInlineCommentText = (
	editorState: string | null | undefined,
): string => {
	if (!editorState) {
		return "";
	}
	let parsed: unknown;
	try {
		parsed = JSON.parse(editorState);
	} catch {
		return "";
	}
	const out: string[] = [];
	collectInlineComments(field(parsed, "root"), out);
	return out.join("\n\n");
};

/**
 * The text a user reviews before it leaves the editor: the trimmed editor
 * text, then the inline comments. It keys a held send, so a change to either
 * drops a Send anyway.
 */
export const forkSecretReviewText = (
	text: string,
	editorState: string | null | undefined,
): string =>
	[text.trim(), forkInlineCommentText(editorState)]
		.filter(Boolean)
		.join("\n\n");

/**
 * Returns a check for a draft about to go to local storage, a serialized
 * editor state or plain text. A draft that looks like it holds a credential
 * must not be stored; the caller keeps the last draft it stored instead.
 */
export const useForkSecretDraftGuard = (): ((draft: string) => boolean) => {
	const enabled = useForkSecretWarningsEnabled();
	return (draft) => {
		if (!enabled) {
			return false;
		}
		const { text, editorState } = parseStoredDraft(draft);
		return hasForkSecret(forkSecretReviewText(text, editorState));
	};
};

/**
 * Returns a check for pasted text that would become a file attachment. Text
 * that looks like it holds a credential pastes inline instead, where the
 * composer highlights it and asks before it is sent or uploaded.
 */
export const useForkSecretPasteGuard = (): ((text: string) => boolean) => {
	const enabled = useForkSecretWarningsEnabled();
	return (text) => enabled && hasForkSecret(text);
};
