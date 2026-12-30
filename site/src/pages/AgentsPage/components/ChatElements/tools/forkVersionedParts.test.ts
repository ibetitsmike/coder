import { describe, expect, it } from "vitest";
import type {
	ChatMessagePart,
	ChatPartOrigin,
	ChatTextPart,
} from "#/api/typesGenerated";
import {
	decodeForkInlineComment,
	decodeForkQuestionAnswer,
	getForkAnswerBody,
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
	const text = (origin?: ChatPartOrigin): ChatMessagePart => ({
		type: "text",
		text: "Hi",
		origin,
	});

	it.each([
		["no text part", [], undefined],
		["legacy parts", [text(), text()], undefined],
		["a user part after a legacy part", [text(), text("user")], "user"],
		[
			"an agent part before a user part",
			[text("agent"), text("user")],
			"agent",
		],
		[
			"a user part before an agent part",
			[text("user"), text("agent")],
			"agent",
		],
		[
			"automation prompt and external event data",
			[text("automation"), text("external")],
			"external",
		],
		[
			"external event data and an automation prompt",
			[text("external"), text("automation")],
			"external",
		],
		[
			"an unknown origin after a user part",
			[text("user"), text("operator" as ChatPartOrigin)],
			"external",
		],
		[
			"a file reference before the text",
			[
				{
					type: "file-reference",
					file_name: "a.go",
					start_line: 1,
					end_line: 2,
					content: "x",
				},
				text("delegation"),
			],
			"delegation",
		],
	] as const)("reads the least trusted origin of %s", (_, content, origin) => {
		expect(getForkMessageOrigin(content)).toBe(origin);
	});
});

describe("origin predicates", () => {
	it.each([
		[undefined, true, undefined],
		["user", true, undefined],
		["agent", false, "From an agent"],
		["delegation", false, "Task from the parent chat"],
		["automation", false, "From an automation"],
		["external", false, "From an integration"],
	] as const)("origin %s", (origin, isUser, label) => {
		expect(isForkUserOrigin(origin)).toBe(isUser);
		expect(getForkOriginLabel(origin ? [origin] : [])).toBe(label);
	});
});

describe("mayBeForkFamilyMessage", () => {
	const text = (origin?: ChatPartOrigin): ChatMessagePart => ({
		type: "text",
		text: "Hi",
		origin,
	});

	it.each([
		["no content", undefined],
		["no text part", []],
		["a legacy part", [text()]],
		["legacy parts", [text(), text()]],
		["an agent part", [text("agent")]],
		["agent parts", [text("agent"), text("agent")]],
		[
			"a file reference before an agent part",
			[
				{
					type: "file-reference",
					file_name: "a.go",
					start_line: 1,
					end_line: 2,
					content: "x",
				},
				text("agent"),
			],
		],
	] as const)("may read %s as an envelope", (_, content) => {
		expect(mayBeForkFamilyMessage(content)).toBe(true);
	});

	it.each([
		["a user part", [text("user")]],
		["a user part before an agent part", [text("user"), text("agent")]],
		["an agent part before a user part", [text("agent"), text("user")]],
		[
			"an automation part before an agent part",
			[text("automation"), text("agent")],
		],
		["a legacy part before an agent part", [text(), text("agent")]],
		["an agent part before a legacy part", [text("agent"), text()]],
		[
			"an agent part before an unknown origin",
			[text("agent"), text("operator" as ChatPartOrigin)],
		],
		["a delegation part", [text("delegation")]],
	] as const)("never reads %s as an envelope", (_, content) => {
		expect(mayBeForkFamilyMessage(content)).toBe(false);
	});
});

describe("getForkOriginLabel", () => {
	it.each([
		[[], undefined],
		[["user", "user"], undefined],
		[["delegation"], "Task from the parent chat"],
		[["delegation", "external"], "From the parent chat and an integration"],
		[["automation", "external"], "From an automation and an integration"],
		[["user", "external"], "From you and an integration"],
		[["user", "agent", "external"], "From you, an agent and an integration"],
	] as const)("labels %j as %s", (origins, label) => {
		expect(getForkOriginLabel(origins)).toBe(label);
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
			origins: ["user"],
			mayBeFamilyMessage: false,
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
			origins: [],
			mayBeFamilyMessage: true,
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

	it("reads the payload of the first text part after an attachment", () => {
		expect(
			getForkMessageParts([
				{
					type: "file",
					media_type: "image/png",
					file_id: "5f8b6a52-3c1e-4c6f-9d6e-2b7a1c0e4f12",
				},
				answerPart(),
			]).payload?.kind,
		).toBe("question-answer");
	});

	it("reads the inline comments that lead a message, in order", () => {
		const second = commentPart({
			text: "Second fallback.",
			payload: {
				source_message_id: 9,
				source_part_index: 2,
				occurrence: 3,
				quote: "Use staging.",
				comment: "And here?",
			},
		});
		const payload = getForkMessageParts([
			commentPart(),
			second,
			{ type: "text", text: "A note.", origin: "user" },
			commentPart(),
		]).payload;
		expect(payload).toEqual({
			kind: "inline-comment",
			text: `${commentPart().text}Second fallback.`,
			comments: [
				expect.objectContaining({ source_message_id: 7, occurrence: 1 }),
				expect.objectContaining({
					source_message_id: 9,
					source_part_index: 2,
					occurrence: 3,
					comment: "And here?",
				}),
			],
		});
	});

	it("ends the inline comments at an attachment", () => {
		const payload = getForkMessageParts([
			commentPart(),
			{
				type: "file",
				media_type: "image/png",
				file_id: "5f8b6a52-3c1e-4c6f-9d6e-2b7a1c0e4f12",
			},
			commentPart(),
		]).payload;
		expect(payload?.kind === "inline-comment" && payload.comments).toHaveLength(
			1,
		);
	});

	it("reads no inline comment after ordinary text", () => {
		expect(
			getForkMessageParts([
				{ type: "text", text: "Before.", origin: "user" },
				commentPart(),
			]).payload,
		).toBeUndefined();
	});

	it("reads every origin once, in order", () => {
		const text = (origin: ChatPartOrigin): ChatMessagePart => ({
			type: "text",
			text: "Hi",
			origin,
		});
		expect(
			getForkMessageParts([
				text("automation"),
				{ type: "text", text: "Legacy." },
				text("operator" as ChatPartOrigin),
				text("automation"),
				text("external"),
			]).origins,
		).toEqual(["automation", "external"]);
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
});
