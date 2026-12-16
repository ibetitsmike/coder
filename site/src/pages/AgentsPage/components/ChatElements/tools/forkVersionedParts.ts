// This file is fork code: it reads the origin and the payloads of the
// versioned message parts of the fork-versioned-parts experiment, which
// docs/fork/versioned-message-parts.md describes, so upstream files only call
// into it.

import {
	type ChatMessagePart,
	type ChatPartOrigin,
	ChatPartOrigins,
} from "#/api/typesGenerated";

/**
 * Returns who a part's text came from: undefined for a part that records no
 * origin, such as a legacy row, and external for a value this build doesn't
 * know, as the server reads it.
 */
export const getForkPartOrigin = (
	part: ChatMessagePart | undefined,
): ChatPartOrigin | undefined => {
	if (part?.type !== "text" || !part.origin) {
		return undefined;
	}
	return ChatPartOrigins.includes(part.origin) ? part.origin : "external";
};

/** Returns the origin of a message's first text part. */
export const getForkMessageOrigin = (
	content: readonly ChatMessagePart[] | undefined,
): ChatPartOrigin | undefined =>
	getForkPartOrigin(content?.find((part) => part.type === "text"));

/**
 * Reports whether text of the origin may be the user's own, such as an answer
 * to a question. A legacy part without an origin reads as it did before.
 */
export const isForkUserOrigin = (origin: ChatPartOrigin | undefined): boolean =>
	origin === undefined || origin === "user";

/**
 * Reports whether text of the origin may be a family message envelope. Only
 * another chat sends one, so text the user typed that looks like an envelope
 * stays the user's text.
 */
export const mayBeForkFamilyMessage = (
	origin: ChatPartOrigin | undefined,
): boolean => origin === undefined || origin === "agent";

/** What a user message's versioned parts tell its renderer. */
export type ForkMessageParts = {
	origin: ChatPartOrigin | undefined;
};

/** Reads the origin of a message. */
export const getForkMessageParts = (
	content: readonly ChatMessagePart[] | undefined,
): ForkMessageParts => ({ origin: getForkMessageOrigin(content) });
