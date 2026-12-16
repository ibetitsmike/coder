// This file is fork code: it reads the origin and the payloads of the
// versioned message parts of the fork-versioned-parts experiment, which
// docs/fork/versioned-message-parts.md describes, so upstream files only call
// into it.

import {
	type ChatInlineCommentPayload,
	type ChatMessagePart,
	type ChatPartKind,
	type ChatPartOrigin,
	ChatPartOrigins,
	type ChatQuestionAnswerPayload,
	type ChatTextPart,
} from "#/api/typesGenerated";
import { asRecord } from "../runtimeTypeUtils";

// The highest payload version of each kind that this build reads, as in
// codersdk/fork_chat_message_parts.go.
const kindVersions: Record<ChatPartKind, number> = {
	"question-answer": 1,
	"inline-comment": 1,
};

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

const originLabels: Record<Exclude<ChatPartOrigin, "user">, string> = {
	automation: "From an automation",
	delegation: "Task from the parent chat",
	agent: "From an agent",
	external: "From an integration",
};

/** Names an origin other than the user's, or returns undefined. */
export const getForkOriginLabel = (
	origin: ChatPartOrigin | undefined,
): string | undefined =>
	origin === undefined || origin === "user" ? undefined : originLabels[origin];

const decodablePayload = (
	part: ChatTextPart,
	kind: ChatPartKind,
): Record<string, unknown> | null => {
	const version = part.kind_version;
	if (
		part.kind !== kind ||
		typeof version !== "number" ||
		!Number.isInteger(version) ||
		version < 1 ||
		version > kindVersions[kind]
	) {
		return null;
	}
	return asRecord(part.payload);
};

const isOptional = (value: unknown, type: "string" | "boolean"): boolean =>
	value === undefined || value === null || typeof value === type;

const isCount = (value: unknown): value is number =>
	typeof value === "number" && Number.isInteger(value);

/**
 * Returns the payload of a question-answer part, or undefined when the part
 * must render from its text. A secret payload that is also declined is not
 * decoded, as on the server.
 */
export const decodeForkQuestionAnswer = (
	part: ChatTextPart,
): ChatQuestionAnswerPayload | undefined => {
	const payload = decodablePayload(part, "question-answer");
	if (
		!payload ||
		typeof payload.tool_call_id !== "string" ||
		payload.tool_call_id === "" ||
		!isOptional(payload.body, "string") ||
		!isOptional(payload.secret, "boolean") ||
		!isOptional(payload.declined, "boolean")
	) {
		return undefined;
	}
	const secret = payload.secret === true;
	const declined = payload.declined === true;
	if (secret && declined) {
		return undefined;
	}
	return {
		tool_call_id: payload.tool_call_id,
		body: typeof payload.body === "string" ? payload.body : undefined,
		secret,
		declined,
	};
};

/**
 * Returns the payload of an inline-comment part, or undefined when the part
 * must render from its text.
 */
export const decodeForkInlineComment = (
	part: ChatTextPart,
): ChatInlineCommentPayload | undefined => {
	const payload = decodablePayload(part, "inline-comment");
	if (
		!payload ||
		!isCount(payload.source_message_id) ||
		!isCount(payload.source_part_index) ||
		!isCount(payload.occurrence) ||
		typeof payload.quote !== "string" ||
		payload.quote === "" ||
		!isOptional(payload.comment, "string")
	) {
		return undefined;
	}
	return {
		source_message_id: payload.source_message_id,
		source_part_index: payload.source_part_index,
		occurrence: payload.occurrence,
		quote: payload.quote,
		comment: typeof payload.comment === "string" ? payload.comment : "",
	};
};

/** The payload of a message's first part, with the text it replaces. */
type ForkPartPayload =
	| { kind: "question-answer"; text: string; answer: ChatQuestionAnswerPayload }
	| { kind: "inline-comment"; text: string; comment: ChatInlineCommentPayload };

/** What a user message's versioned parts tell its renderer. */
export type ForkMessageParts = {
	origin: ChatPartOrigin | undefined;
	payload: ForkPartPayload | undefined;
};

/** Reads the origin of a message and the payload of its first part. */
export const getForkMessageParts = (
	content: readonly ChatMessagePart[] | undefined,
): ForkMessageParts => {
	const origin = getForkMessageOrigin(content);
	const firstPart = content?.at(0);
	if (firstPart?.type !== "text") {
		return { origin, payload: undefined };
	}
	const answer = decodeForkQuestionAnswer(firstPart);
	if (answer) {
		return {
			origin,
			payload: { kind: "question-answer", text: firstPart.text, answer },
		};
	}
	const comment = decodeForkInlineComment(firstPart);
	return {
		origin,
		payload: comment
			? { kind: "inline-comment", text: firstPart.text, comment }
			: undefined,
	};
};

/** Renders a question-answer payload as the body under the Answer label. */
export const getForkAnswerBody = (
	answer: ChatQuestionAnswerPayload,
): string => {
	if (answer.secret) {
		return "Secret answer given. The value is stored outside the chat.";
	}
	if (answer.declined) {
		return "Declined to answer.";
	}
	return answer.body ?? "";
};

/** Renders an inline-comment payload as a Markdown quote and the comment. */
export const getForkInlineCommentMarkdown = (
	comment: ChatInlineCommentPayload,
): string => {
	const quote = comment.quote
		.split("\n")
		.map((line) => `> ${line}`)
		.join("\n");
	return `${quote}\n\n${comment.comment}`;
};
