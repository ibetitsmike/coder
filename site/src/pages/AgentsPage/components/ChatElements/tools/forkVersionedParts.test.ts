import { describe, expect, it } from "vitest";
import type { ChatPartOrigin, ChatTextPart } from "#/api/typesGenerated";
import {
	decodeForkInlineComment,
	decodeForkQuestionAnswer,
	getForkAnswerBody,
	getForkInlineCommentMarkdown,
	getForkMessageOrigin,
	getForkMessageParts,
	getForkOriginLabel,
	getForkPartOrigin,
	isForkUserOrigin,
	mayBeForkFamilyMessage,
} from "./forkVersionedParts";

const answerText = "Answer to ask_user_question call call_1:\nStaging.";

const answerPart = (overrides: Partial<ChatTextPart> = {}): ChatTextPart => ({
	type: "text",
	text: answerText,
	kind: "question-answer",
	kind_version: 1,
	payload: { tool_call_id: "call_1", body: "Staging." },
	origin: "user",
	...overrides,
});

const commentPart = (overrides: Partial<ChatTextPart> = {}): ChatTextPart => ({
	type: "text",
	text: "Comment on message 7:\n> Use staging.\n\nWhy not prod?",
	kind: "inline-comment",
	kind_version: 1,
	payload: {
		source_message_id: 7,
		source_part_index: 0,
		occurrence: 1,
		quote: "Use staging.",
		comment: "Why not prod?",
	},
	origin: "user",
	...overrides,
});

describe("getForkPartOrigin", () => {
	it("returns no origin for a legacy part", () => {
		expect(getForkPartOrigin({ type: "text", text: "Hi" })).toBeUndefined();
	});

	it("reads an origin it doesn't know as external", () => {
		expect(
			getForkPartOrigin({
				type: "text",
				text: "Hi",
				origin: "operator" as ChatPartOrigin,
			}),
		).toBe("external");
	});

	it("keeps a known origin", () => {
		expect(
			getForkPartOrigin({ type: "text", text: "Hi", origin: "delegation" }),
		).toBe("delegation");
	});
});

describe("getForkMessageOrigin", () => {
	it("reads the first text part", () => {
		expect(
			getForkMessageOrigin([
				{
					type: "file-reference",
					file_name: "a.go",
					start_line: 1,
					end_line: 2,
					content: "x",
				},
				{ type: "text", text: "Hi", origin: "agent" },
				{ type: "text", text: "Bye", origin: "user" },
			]),
		).toBe("agent");
	});
});

describe("origin predicates", () => {
	it.each([
		[undefined, true, true, undefined],
		["user", true, false, undefined],
		["agent", false, true, "From an agent"],
		["delegation", false, false, "Task from the parent chat"],
		["automation", false, false, "From an automation"],
		["external", false, false, "From an integration"],
	] as const)("origin %s", (origin, isUser, mayBeFamily, label) => {
		expect(isForkUserOrigin(origin)).toBe(isUser);
		expect(mayBeForkFamilyMessage(origin)).toBe(mayBeFamily);
		expect(getForkOriginLabel(origin)).toBe(label);
	});
});

describe("decodeForkQuestionAnswer", () => {
	it("decodes a version 1 answer", () => {
		expect(decodeForkQuestionAnswer(answerPart())).toEqual({
			tool_call_id: "call_1",
			body: "Staging.",
			secret: false,
			declined: false,
		});
	});

	it.each([
		["an unknown version", { kind_version: 2 }],
		["version 0", { kind_version: 0 }],
		["a fractional version", { kind_version: 1.5 }],
		["no version", { kind_version: undefined }],
		["another kind", { kind: "inline-comment" as const }],
		["a payload that isn't an object", { payload: "call_1" }],
		["no call ID", { payload: { body: "Staging." } }],
		["a body that isn't a string", { payload: { tool_call_id: "c", body: 1 } }],
		[
			"a secret answer that is also declined",
			{ payload: { tool_call_id: "c", secret: true, declined: true } },
		],
	])("does not decode %s", (_, overrides) => {
		expect(decodeForkQuestionAnswer(answerPart(overrides))).toBeUndefined();
	});
});

describe("decodeForkInlineComment", () => {
	it("decodes a version 1 comment", () => {
		expect(decodeForkInlineComment(commentPart())).toEqual({
			source_message_id: 7,
			source_part_index: 0,
			occurrence: 1,
			quote: "Use staging.",
			comment: "Why not prod?",
		});
	});

	it.each([
		["an unknown version", { kind_version: 2 }],
		[
			"an empty quote",
			{
				payload: {
					source_message_id: 7,
					source_part_index: 0,
					occurrence: 1,
					quote: "",
				},
			},
		],
		[
			"a count that isn't an integer",
			{
				payload: {
					source_message_id: "7",
					source_part_index: 0,
					occurrence: 1,
					quote: "Use staging.",
				},
			},
		],
	])("does not decode %s", (_, overrides) => {
		expect(decodeForkInlineComment(commentPart(overrides))).toBeUndefined();
	});
});

describe("getForkMessageParts", () => {
	it("reads the payload of the first part with the text it replaces", () => {
		expect(getForkMessageParts([answerPart()])).toEqual({
			origin: "user",
			payload: {
				kind: "question-answer",
				text: answerText,
				answer: {
					tool_call_id: "call_1",
					body: "Staging.",
					secret: false,
					declined: false,
				},
			},
		});
	});

	it("reads no payload from a legacy part", () => {
		expect(getForkMessageParts([{ type: "text", text: answerText }])).toEqual({
			origin: undefined,
			payload: undefined,
		});
	});

	it("reads no payload past the first part", () => {
		expect(
			getForkMessageParts([
				{ type: "text", text: "Before.", origin: "user" },
				answerPart(),
			]).payload,
		).toBeUndefined();
	});
});

describe("payload text", () => {
	it("never shows a secret answer's body", () => {
		expect(
			getForkAnswerBody({
				tool_call_id: "c",
				body: "the value",
				secret: true,
			}),
		).not.toContain("the value");
	});

	it("says a declined answer was declined", () => {
		expect(getForkAnswerBody({ tool_call_id: "c", declined: true })).toBe(
			"Declined to answer.",
		);
	});

	it("quotes each line of a comment's quote", () => {
		expect(
			getForkInlineCommentMarkdown({
				source_message_id: 7,
				source_part_index: 0,
				occurrence: 1,
				quote: "One.\nTwo.",
				comment: "Why?",
			}),
		).toBe("> One.\n> Two.\n\nWhy?");
	});
});
