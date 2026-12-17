import { describe, expect, it } from "vitest";
import type { ChatMessage } from "#/api/typesGenerated";
import { MockChatMessage } from "#/testHelpers/chatEntities";
import {
	findForkQuoteRange,
	getForkResponseSource,
	isForkQuoteSourceLoaded,
} from "./forkInlineComments";
import { parseMessagesWithMergedTools } from "./messageParsing";

const assistant = (content: ChatMessage["content"]): ChatMessage => ({
	...MockChatMessage,
	id: 7,
	role: "assistant",
	content,
});

const comment = {
	source_message_id: 7,
	source_part_index: 0,
	occurrence: 1,
	quote: "Use staging.",
	comment: "Why?",
};

const sourcesOf = (message: ChatMessage) => {
	const [entry] = parseMessagesWithMergedTools([message]);
	return entry.parsed.blocks.map((block) => getForkResponseSource(block));
};

describe("forkTagResponseSources", () => {
	it("tags each response block with the first text part it renders", () => {
		expect(
			sourcesOf(
				assistant([
					{ type: "text", text: "First " },
					{ type: "text", text: "and more." },
					{ type: "tool-call", tool_call_id: "call_1", tool_name: "execute" },
					{ type: "text", text: "After the tool." },
				]),
			),
		).toEqual([
			{ messageId: 7, partIndex: 0 },
			undefined,
			{ messageId: 7, partIndex: 3 },
		]);
	});

	it("tags the text before trailing citations", () => {
		expect(
			sourcesOf(
				assistant([
					{ type: "source", url: "https://example.com", title: "Example" },
					{ type: "text", text: "Cited text." },
				]),
			),
		).toEqual([{ messageId: 7, partIndex: 1 }, undefined]);
	});

	it("tags no block of a user message", () => {
		expect(
			sourcesOf({
				...assistant([{ type: "text", text: "Mine." }]),
				role: "user",
			}),
		).toEqual([undefined]);
	});
});

describe("isForkQuoteSourceLoaded", () => {
	it.each([
		["a loaded text part", assistant([{ type: "text", text: "x" }]), true],
		[
			"a part that is not text",
			assistant([{ type: "reasoning", text: "x" }]),
			false,
		],
		[
			"a user message",
			{ ...assistant([{ type: "text", text: "x" }]), role: "user" as const },
			false,
		],
		[
			"another message",
			{ ...assistant([{ type: "text", text: "x" }]), id: 8 },
			false,
		],
	])("reports %s", (_, message, loaded) => {
		expect(isForkQuoteSourceLoaded([{ message }], comment)).toBe(loaded);
	});
});

describe("findForkQuoteRange", () => {
	const root = () => {
		const element = document.createElement("div");
		element.innerHTML =
			"<p>Use <strong>staging</strong>. Then</p><p>Use staging. again, aaa</p>";
		return element;
	};

	it("finds a quote that spans elements", () => {
		expect(findForkQuoteRange(root(), "Use staging.", 1)?.toString()).toBe(
			"Use staging.",
		);
	});

	it("finds the occurrence of a repeated quote", () => {
		const range = findForkQuoteRange(root(), "Use staging.", 2);
		expect(range?.toString()).toBe("Use staging.");
		expect(range?.startContainer.textContent).toBe("Use staging. again, aaa");
		expect(range?.startOffset).toBe(0);
	});

	it("counts overlapping matches", () => {
		const range = findForkQuoteRange(root(), "aa", 2);
		expect(range?.startOffset).toBe("Use staging. again, a".length);
	});

	// A fenced code block renders its lines in the open shadow root of its
	// viewer, after the viewer's own styles.
	const rootWithCode = () => {
		const element = document.createElement("div");
		const before = document.createElement("p");
		before.textContent = "Run make. Then";
		const host = document.createElement("div");
		host.attachShadow({ mode: "open" }).innerHTML =
			"<style>Run make.</style><pre><code>Run make.</code></pre>";
		const after = document.createElement("p");
		after.textContent = "Run make. again";
		element.append(before, host, after);
		return element;
	};

	it("counts a code block's text in the order it renders", () => {
		const root = rootWithCode();
		const code = findForkQuoteRange(root, "Run make.", 2);
		expect(code?.toString()).toBe("Run make.");
		expect(code?.startContainer.parentElement?.localName).toBe("code");
		const prose = findForkQuoteRange(root, "Run make.", 3);
		expect(prose?.startContainer.textContent).toBe("Run make. again");
		expect(findForkQuoteRange(root, "Run make.", 4)).toBeUndefined();
	});

	it("matches no quote across a code block's edge", () => {
		const element = document.createElement("div");
		const before = document.createElement("p");
		before.textContent = "xa";
		const host = document.createElement("div");
		host.attachShadow({ mode: "open" }).textContent = "b";
		const after = document.createElement("p");
		after.textContent = "ab";
		element.append(before, host, after);

		// The joined text "xabab" holds "ab" across the edge first.
		const range = findForkQuoteRange(element, "ab", 1);
		expect(range?.toString()).toBe("ab");
		expect(range?.startContainer).toBe(after.firstChild);
		expect(findForkQuoteRange(element, "ab", 2)).toBeUndefined();
		expect(findForkQuoteRange(element, "xab", 1)).toBeUndefined();
		expect(findForkQuoteRange(element, "bab", 1)).toBeUndefined();
	});

	it.each([
		["an occurrence that is not there", "Use staging.", 3],
		["a quote that is not there", "Use prod.", 1],
		["an empty quote", "", 1],
		["an occurrence below one", "Use staging.", 0],
	])("finds nothing for %s", (_, quote, occurrence) => {
		expect(findForkQuoteRange(root(), quote, occurrence)).toBeUndefined();
	});
});
