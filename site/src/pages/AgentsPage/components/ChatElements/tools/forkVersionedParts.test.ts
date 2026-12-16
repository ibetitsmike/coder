import { describe, expect, it } from "vitest";
import type { ChatMessagePart, ChatPartOrigin } from "#/api/typesGenerated";
import {
	getForkMessageOrigin,
	getForkPartOrigin,
	isForkUserOrigin,
	mayBeForkFamilyMessage,
} from "./forkVersionedParts";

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
		[undefined, true, true],
		["user", true, false],
		["agent", false, true],
		["delegation", false, false],
		["automation", false, false],
		["external", false, false],
	] as const)("origin %s", (origin, isUser, mayBeFamily) => {
		expect(isForkUserOrigin(origin)).toBe(isUser);
		expect(mayBeForkFamilyMessage(origin)).toBe(mayBeFamily);
	});
});
