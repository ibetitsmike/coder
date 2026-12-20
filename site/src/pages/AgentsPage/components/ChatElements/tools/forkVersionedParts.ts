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

// Orders origins from the most trusted to the least trusted, as
// forkPartOriginRank in coderd/x/chatd/fork_part_origins.go does.
const originRanks: Record<ChatPartOrigin, number> = {
	user: 0,
	automation: 1,
	delegation: 1,
	agent: 2,
	external: 3,
};

/**
 * Returns the least trusted origin of a message's text parts, so text that
 * the user didn't write never reads as the user's because another part is.
 * A part without an origin counts for nothing, as on the server.
 */
export const getForkMessageOrigin = (
	content: readonly ChatMessagePart[] | undefined,
): ChatPartOrigin | undefined => {
	let least: ChatPartOrigin | undefined;
	for (const part of content ?? []) {
		const origin = getForkPartOrigin(part);
		if (origin && (!least || originRanks[origin] > originRanks[least])) {
			least = origin;
		}
	}
	return least;
};

/**
 * Reports whether text of the origin may be the user's own, such as an answer
 * to a question. A legacy part without an origin reads as it did before.
 */
export const isForkUserOrigin = (origin: ChatPartOrigin | undefined): boolean =>
	origin === undefined || origin === "user";

/**
 * Reports whether a message's text may be a family message envelope. Only
 * another chat sends one, so every text part must record the agent origin,
 * or, as in a legacy row, none may record an origin. Text that mixes the
 * agent's with the user's, an automation's or a legacy part's stays text,
 * even though the agent is its least trusted origin.
 */
export const mayBeForkFamilyMessage = (
	content: readonly ChatMessagePart[] | undefined,
): boolean => {
	const texts = (content ?? []).filter((part) => part.type === "text");
	return (
		texts.every((part) => !part.origin) ||
		texts.every((part) => part.origin === "agent")
	);
};

const originPhrases: Record<ChatPartOrigin, string> = {
	user: "you",
	automation: "an automation",
	delegation: "the parent chat",
	agent: "an agent",
	external: "an integration",
};

/**
 * Names where a message came from when not all of it is the user's, or
 * returns undefined. It names every origin its text parts record, so text an
 * integration sent never reads as the automation's or the parent chat's.
 */
export const getForkOriginLabel = (
	origins: readonly ChatPartOrigin[],
): string | undefined => {
	if (origins.every((origin) => origin === "user")) {
		return undefined;
	}
	if (origins.length === 1 && origins[0] === "delegation") {
		return "Task from the parent chat";
	}
	const phrases = origins.map((origin) => originPhrases[origin]);
	const last = phrases.pop();
	return phrases.length > 0
		? `From ${phrases.join(", ")} and ${last}`
		: `From ${last}`;
};

/** Returns the distinct origins of a message's text parts, in order. */
const getForkMessageOrigins = (
	content: readonly ChatMessagePart[] | undefined,
): ChatPartOrigin[] => {
	const origins: ChatPartOrigin[] = [];
	for (const part of content ?? []) {
		const origin = getForkPartOrigin(part);
		if (origin && !origins.includes(origin)) {
			origins.push(origin);
		}
	}
	return origins;
};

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

/**
 * Returns the content without its decodable inline-comment parts, whose text
 * an edit leaves out because it restores them as chips.
 */
export const forkWithoutInlineComments = (
	content: readonly ChatMessagePart[] | undefined,
): readonly ChatMessagePart[] | undefined =>
	content?.filter(
		(part) => part.type !== "text" || !decodeForkInlineComment(part),
	);

/**
 * Counts the decodable inline-comment parts that lead the content, which a
 * send puts ahead of the rest of the message.
 */
export const forkLeadingInlineCommentCount = (
	content: readonly ChatMessagePart[] | undefined,
): number => {
	const index = (content ?? []).findIndex(
		(part) => part.type !== "text" || !decodeForkInlineComment(part),
	);
	return index < 0 ? (content?.length ?? 0) : index;
};

/**
 * The payload of a message's first text part, or of the run of inline-comment
 * parts that leads the message, with the text it replaces.
 */
type ForkPartPayload =
	| { kind: "question-answer"; text: string; answer: ChatQuestionAnswerPayload }
	| {
			kind: "inline-comment";
			text: string;
			comments: readonly ChatInlineCommentPayload[];
	  };

/** What a user message's versioned parts tell its renderer. */
export type ForkMessageParts = {
	/** The least trusted origin of the text parts. */
	origin: ChatPartOrigin | undefined;
	/** Every origin the text parts record, in order, for the label. */
	origins: readonly ChatPartOrigin[];
	/** Whether the text may be a family message envelope. */
	mayBeFamilyMessage: boolean;
	payload: ForkPartPayload | undefined;
};

/**
 * Returns the inline comments that the message's text parts start with, in
 * order, and their joined text. The run ends at the first part that is not a
 * decodable inline comment.
 */
const getLeadingInlineComments = (
	content: readonly ChatMessagePart[],
): { text: string; comments: ChatInlineCommentPayload[] } => {
	const comments: ChatInlineCommentPayload[] = [];
	let text = "";
	const start = content.findIndex((part) => part.type === "text");
	for (const part of content.slice(start)) {
		const comment =
			part.type === "text" ? decodeForkInlineComment(part) : undefined;
		if (part.type !== "text" || !comment) {
			break;
		}
		comments.push(comment);
		text += part.text;
	}
	return { text, comments };
};

/**
 * Reads the origins of a message and the payload of its first text part, or
 * of the inline comments that lead it. Only those payloads render: a later
 * versioned part renders from its text.
 */
export const getForkMessageParts = (
	content: readonly ChatMessagePart[] | undefined,
): ForkMessageParts => {
	const origin = getForkMessageOrigin(content);
	const origins = getForkMessageOrigins(content);
	const mayBeFamilyMessage = mayBeForkFamilyMessage(content);
	const firstText = content?.find((part) => part.type === "text");
	if (firstText?.type !== "text") {
		return { origin, origins, mayBeFamilyMessage, payload: undefined };
	}
	const answer = decodeForkQuestionAnswer(firstText);
	if (answer) {
		return {
			origin,
			origins,
			mayBeFamilyMessage,
			payload: { kind: "question-answer", text: firstText.text, answer },
		};
	}
	const { text, comments } = getLeadingInlineComments(content ?? []);
	return {
		origin,
		origins,
		mayBeFamilyMessage,
		payload:
			comments.length > 0
				? { kind: "inline-comment", text, comments }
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
