import { describe, expect, it } from "vitest";
import type { ChatPartOrigin } from "#/api/typesGenerated";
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
