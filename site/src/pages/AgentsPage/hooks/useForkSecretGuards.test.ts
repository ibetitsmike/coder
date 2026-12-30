import { describe, expect, it } from "vitest";
import { MockInlineCommentPayload } from "#/testHelpers/forkVersionedParts";
import fixtures from "../utils/forkSecretFixtures.json";
import { hasForkSecret } from "../utils/forkSecretScan";
import {
	forkInlineCommentText,
	forkSecretReviewText,
} from "./useForkSecretGuards";

// A synthetic value from the fixtures, joined at run time so the source holds
// no whole credential.
const secret = fixtures.secrets
	.map((fixture) => fixture.parts.join(""))
	.find((value) => !value.includes("\n"));
if (!secret) {
	throw new Error("the fixtures hold no one-line secret");
}

const editorState = (...children: Record<string, unknown>[]) =>
	JSON.stringify({
		root: {
			type: "root",
			version: 1,
			children: [{ type: "paragraph", version: 1, children }],
		},
	});

const chip = (overrides: Partial<typeof MockInlineCommentPayload> = {}) => ({
	type: "fork-inline-comment",
	version: 1,
	comment: { ...MockInlineCommentPayload, ...overrides },
});

describe("forkInlineCommentText", () => {
	it("reads the quote and the note of every chip in order", () => {
		const state = editorState(
			chip({ quote: "First quote.", comment: "First note." }),
			{ type: "text", version: 1, text: "typed" },
			chip({ quote: "Second quote.", comment: "Second note." }),
		);
		expect(forkInlineCommentText(state)).toBe(
			"First quote.\n\nFirst note.\n\nSecond quote.\n\nSecond note.",
		);
	});

	it("finds a value in the note or the quote", () => {
		expect(
			hasForkSecret(
				forkInlineCommentText(editorState(chip({ comment: secret }))),
			),
		).toBe(true);
		expect(
			hasForkSecret(
				forkInlineCommentText(editorState(chip({ quote: secret }))),
			),
		).toBe(true);
	});

	it("does not read file reference content", () => {
		const state = editorState({
			type: "file-reference",
			version: 1,
			fileName: "main.go",
			startLine: 1,
			endLine: 2,
			content: secret,
		});
		expect(forkInlineCommentText(state)).toBe("");
	});

	it("reads nothing from a legacy plain text draft or bad JSON", () => {
		expect(forkInlineCommentText(undefined)).toBe("");
		expect(forkInlineCommentText("plain draft")).toBe("");
		expect(forkInlineCommentText('{"root":')).toBe("");
		expect(forkInlineCommentText("null")).toBe("");
		expect(
			forkInlineCommentText(
				editorState({ ...chip(), comment: "not a payload" }),
			),
		).toBe("");
	});
});

describe("forkSecretReviewText", () => {
	it("joins the trimmed text and the chips, so a chip change changes it", () => {
		const one = editorState(chip({ comment: "Why?" }));
		const two = editorState(chip({ comment: "Why not?" }));
		expect(forkSecretReviewText("  Ship it.  ", one)).toBe(
			"Ship it.\n\nUse staging.\n\nWhy?",
		);
		expect(forkSecretReviewText("Ship it.", one)).not.toBe(
			forkSecretReviewText("Ship it.", two),
		);
		expect(forkSecretReviewText(" Ship it. ", undefined)).toBe("Ship it.");
		expect(forkSecretReviewText("", one)).toBe("Use staging.\n\nWhy?");
	});
});
