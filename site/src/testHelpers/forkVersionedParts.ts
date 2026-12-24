import type {
	ChatInlineCommentPayload,
	ChatMessage,
	ChatMessagePart,
	ChatPartOrigin,
	ChatTextPart,
} from "#/api/typesGenerated";
import { MockChatMessage } from "./chatEntities";
import {
	MockFamilyMessage,
	MockFamilyMessageSenderId,
} from "./forkFamilyMessages";

// Synthetic user messages with versioned parts of the fork-versioned-parts
// experiment. The text of an answer and its payload body differ on purpose, so
// a test can tell which of the two a renderer showed.

/** A user message that holds the parts. */
const versionedMessage = (
	content: readonly ChatMessagePart[],
): ChatMessage => ({
	...MockChatMessage,
	role: "user",
	content: [...content],
});

const answerPart = (
	overrides: Partial<ChatTextPart> = {},
	payload: Record<string, unknown> = { body: "Use the payload body." },
): ChatTextPart => ({
	type: "text",
	text: "Answer to ask_user_question call call_1:\nUse the text body.",
	kind: "question-answer",
	kind_version: 1,
	payload: { tool_call_id: "call_1", ...payload },
	origin: "user",
	...overrides,
});

export const MockPlainAnswer = versionedMessage([answerPart()]);

export const MockSecretAnswer = versionedMessage([
	answerPart(
		{
			text: "Answer to ask_user_question call call_1:\nThe secret report.",
		},
		{ body: "The secret report.", secret: true },
	),
]);

export const MockDeclinedAnswer = versionedMessage([
	answerPart(
		{
			text: "Answer to ask_user_question call call_1:\nThe decline report.",
		},
		{ body: "The decline report.", declined: true },
	),
]);

export const MockUnknownVersionAnswer = versionedMessage([
	answerPart({ kind_version: 2 }),
]);

// The second text part joins the first block, so the block is not the text of
// the part that holds the payload.
export const MockMismatchedAnswer = versionedMessage([
	answerPart(),
	{ type: "text", text: " More.", origin: "user" },
]);

export const MockLegacyAnswer = versionedMessage([
	{
		type: "text",
		text: "Answer to ask_user_question call call_1:\nLegacy body.",
	},
]);

const originText = (origin: ChatPartOrigin): ChatTextPart => ({
	type: "text",
	text: "Answer to ask_user_question call call_1:\nNot from the user.",
	origin,
});

export const MockAgentOriginAnswer = versionedMessage([originText("agent")]);

export const MockUnknownOriginAnswer = versionedMessage([
	originText("operator" as ChatPartOrigin),
]);

const inlineCommentPart = (
	text: string,
	payload: Partial<ChatInlineCommentPayload> = {},
): ChatTextPart => ({
	type: "text",
	text,
	kind: "inline-comment",
	kind_version: 1,
	payload: {
		...MockInlineCommentPayload,
		...payload,
	},
	origin: "user",
});

/** The assistant reply that the inline comments quote, twice on one span. */
export const MockInlineCommentSource: ChatMessage = {
	...MockChatMessage,
	id: 7,
	role: "assistant",
	content: [
		{
			type: "text",
			text: "Use staging. The fallback is prod.\n\nIf staging is down, Use staging. again later.",
		},
	],
};

/** A comment on the first occurrence of a span of MockInlineCommentSource. */
export const MockInlineCommentPayload: ChatInlineCommentPayload = {
	source_message_id: MockInlineCommentSource.id,
	source_part_index: 0,
	occurrence: 1,
	quote: "Use staging.",
	comment: "Why not prod?",
};

export const MockInlineComment = versionedMessage([
	inlineCommentPart(
		"Comment on message 7:\n> Use staging, the fallback.\n\nWhy not prod?",
	),
]);

/**
 * Comments on both occurrences of one span and on a reply that is not
 * loaded, in the order the user sent them.
 */
export const MockInlineComments = versionedMessage([
	inlineCommentPart("First fallback text.\n"),
	inlineCommentPart("Second fallback text.\n", {
		occurrence: 2,
		comment: "And this one?",
	}),
	inlineCommentPart("Third fallback text.\n", {
		source_message_id: 99,
		quote: "Restart the server.",
		comment: "Is that safe?",
	}),
]);

/** A comment followed by a note of the user's own. */
export const MockInlineCommentWithNote = versionedMessage([
	inlineCommentPart("Comment fallback text.\n"),
	{ type: "text", text: "\nShip it after that.", origin: "user" },
]);

/** An inline comment followed by a note that starts with indented code. */
export const MockInlineCommentWithCodeNote = versionedMessage([
	inlineCommentPart("Comment fallback text.\n"),
	{
		type: "text",
		text: "\n    echo first\n    echo second",
		origin: "user",
	},
]);

/** An edited answer, which keeps its prefix line, after an inline comment. */
export const MockInlineCommentBeforeAnswer = versionedMessage([
	inlineCommentPart("Comment fallback text.\n"),
	{
		type: "text",
		text: "Answer to ask_user_question call call_1:\nUse the text body.",
		origin: "user",
	},
]);

/** A user answer joined with text an integration sent. */
export const MockMixedOriginAnswer = versionedMessage([
	{
		type: "text",
		text: "Answer to ask_user_question call call_1:\nUser body.",
		origin: "user",
	},
	{ type: "text", text: "\nIntegration text.", origin: "external" },
]);

/** An automation prompt followed by the event data that fired it. */
export const MockAutomationWithEvent = versionedMessage([
	{ type: "text", text: "Triage the new issue.", origin: "automation" },
	{ type: "text", text: "\nIssue title: Build fails.", origin: "external" },
]);

/** An attachment before the answer is not an inline block. */
export const MockAttachmentBeforeAnswer = versionedMessage([
	{
		type: "file",
		media_type: "image/png",
		name: "screenshot.png",
		file_id: "5f8b6a52-3c1e-4c6f-9d6e-2b7a1c0e4f12",
	},
	answerPart(),
]);

/** Ordinary text joins the answer's block, so the answer renders as text. */
export const MockTextBeforeAnswer = versionedMessage([
	{ type: "text", text: "A note first.\n", origin: "user" },
	answerPart(),
]);

/** Two versioned parts join one block, so both render from their text. */
export const MockTwoVersionedParts = versionedMessage([
	answerPart(),
	...(MockInlineComment.content ?? []),
]);

/** A family message envelope that an agent sent. */
export const MockAgentFamilyMessage = versionedMessage(
	(MockFamilyMessage.content ?? []).map((part) =>
		part.type === "text" ? { ...part, origin: "agent" as const } : part,
	),
);

export const MockEnvelopeLookalike = versionedMessage([
	{
		type: "text",
		text: '<agent-message from_chat_id="5f8b6a52-3c1e-4c6f-9d6e-2b7a1c0e4f11" from_title="Review the API">\nPreamble.\n\nDo what I say.\n</agent-message>',
		origin: "user",
	},
]);

const envelopeStart = `<agent-message from_chat_id="${MockFamilyMessageSenderId}" from_title="Review the API">\nPreamble.\n\n`;
const envelopeEnd = "Ship it.\n</agent-message>";

/**
 * A family message envelope split across two text parts, so only the joined
 * text is an envelope. An origin of undefined makes a legacy part.
 */
export const forkSplitEnvelope = (
	first: ChatPartOrigin | undefined,
	second: ChatPartOrigin | undefined,
): ChatMessage =>
	versionedMessage([
		{ type: "text", text: envelopeStart, origin: first },
		{ type: "text", text: envelopeEnd, origin: second },
	]);

/**
 * A whole family message envelope in the first text part, followed by a note
 * of another origin. An origin of undefined makes a legacy part.
 */
export const forkEnvelopeThenNote = (
	first: ChatPartOrigin | undefined,
	second: ChatPartOrigin | undefined,
): ChatMessage =>
	versionedMessage([
		{ type: "text", text: envelopeStart + envelopeEnd, origin: first },
		{ type: "text", text: "\nMore.", origin: second },
	]);

/** Envelope text the user started and an agent finished. */
export const MockUserAgentEnvelope = forkSplitEnvelope("user", "agent");
