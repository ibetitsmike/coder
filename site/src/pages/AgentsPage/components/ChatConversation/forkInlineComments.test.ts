import { describe, expect, it } from "vitest";
import type { ChatMessage } from "#/api/typesGenerated";
import { MockChatMessage } from "#/testHelpers/chatEntities";
import {
	findForkQuoteRange,
	forkQuoteFromRange,
	forkQuoteFromSelection,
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

describe("forkQuoteFromRange", () => {
	// The fixtures keep references to the nodes they select, as the browser
	// hands them to a selection.
	const block = (...children: Node[]) => {
		const element = document.createElement("div");
		element.dataset.forkSourceMessage = "7";
		element.dataset.forkSourcePart = "2";
		element.append(...children);
		return element;
	};
	const paragraph = (...content: (Node | string)[]) => {
		const element = document.createElement("p");
		element.append(...content);
		return element;
	};
	// A fenced code block renders its lines in an open shadow root.
	const codeBlock = (code: Text) => {
		const host = document.createElement("div");
		host.attachShadow({ mode: "open" }).append(code);
		return host;
	};
	const span = (
		startContainer: Node,
		startOffset: number,
		endContainer: Node,
		endOffset: number,
	) =>
		new StaticRange({ startContainer, startOffset, endContainer, endOffset });

	it("tells a repeated span from the first one and finds it again", () => {
		const second = new Text("Use staging. again");
		const element = block(paragraph("Use staging. Then"), paragraph(second));
		const candidate = forkQuoteFromRange(span(second, 0, second, 12));
		expect(candidate).toEqual({
			source_message_id: 7,
			source_part_index: 2,
			quote: "Use staging.",
			occurrence: 2,
		});
		const range = findForkQuoteRange(
			element,
			candidate?.quote ?? "",
			candidate?.occurrence ?? 0,
		);
		expect(range?.startContainer).toBe(second);
	});

	it("quotes the rendered text of a Markdown selection verbatim", () => {
		const first = new Text("Use ");
		const last = new Text("Next");
		const strong = document.createElement("strong");
		strong.append("staging");
		block(paragraph(first, strong, ". "), paragraph(last));
		expect(forkQuoteFromRange(span(first, 0, last, 0))).toMatchObject({
			quote: "Use staging. ",
			occurrence: 1,
		});
	});

	it("keeps the indentation and line end of a code selection and finds it again", () => {
		const code = new Text("return a\n  return a\n}");
		const element = block(paragraph("Then:"), codeBlock(code));
		const candidate = forkQuoteFromRange(span(code, 9, code, 20));
		expect(candidate).toEqual({
			source_message_id: 7,
			source_part_index: 2,
			quote: "  return a\n",
			occurrence: 1,
		});
		const range = findForkQuoteRange(
			element,
			candidate?.quote ?? "",
			candidate?.occurrence ?? 0,
		);
		expect({
			container: range?.startContainer,
			offset: range?.startOffset,
			text: range?.toString(),
		}).toEqual({ container: code, offset: 9, text: "  return a\n" });
	});

	it("counts overlapping matches as findForkQuoteRange does", () => {
		const text = new Text("aaa");
		block(paragraph(text));
		expect(forkQuoteFromRange(span(text, 1, text, 3))).toMatchObject({
			quote: "aa",
			occurrence: 2,
		});
	});

	it("counts matches in a code block before the selection", () => {
		const after = new Text("Run make.");
		const element = block(
			paragraph("Run make."),
			codeBlock(new Text("Run make.")),
			paragraph(after),
		);
		const candidate = forkQuoteFromRange(span(after, 0, after, 9));
		expect(candidate?.occurrence).toBe(3);
		expect(
			findForkQuoteRange(element, "Run make.", candidate?.occurrence ?? 0)
				?.startContainer,
		).toBe(after);
	});

	it("quotes a selection inside a code block", () => {
		const code = new Text("Run make. twice");
		block(paragraph("Run make."), codeBlock(code));
		expect(forkQuoteFromRange(span(code, 0, code, 9))).toMatchObject({
			quote: "Run make.",
			occurrence: 2,
		});
	});

	it("quotes nothing across a code block's edge", () => {
		const before = new Text("Run make.");
		const code = new Text("make");
		const after = new Text("Then");
		block(paragraph(before), codeBlock(code), paragraph(after));
		expect(forkQuoteFromRange(span(before, 0, code, 2))).toBeUndefined();
		expect(forkQuoteFromRange(span(before, 0, after, 4))).toBeUndefined();
	});

	it("quotes nothing through a code block that ends the selection", () => {
		const before = new Text("Run make.");
		const after = new Text("Then");
		const host = codeBlock(new Text("make"));
		const element = block(paragraph(before), host, paragraph(after));
		// The browser ends a selection at a block's boundary or at the start
		// of the next paragraph; both hold the whole code block.
		expect(forkQuoteFromRange(span(before, 0, element, 2))).toBeUndefined();
		expect(forkQuoteFromRange(span(before, 0, after, 0))).toBeUndefined();
		// Up to the code block, into its host as a triple click ends, or
		// from just after it, the quote stands.
		expect(forkQuoteFromRange(span(before, 0, element, 1))).toMatchObject({
			quote: "Run make.",
		});
		expect(forkQuoteFromRange(span(before, 0, host, 0))).toMatchObject({
			quote: "Run make.",
		});
		expect(forkQuoteFromRange(span(element, 2, after, 4))).toMatchObject({
			quote: "Then",
		});
	});

	it("quotes a paragraph whose selection stops at a code block's first line", () => {
		// Chromium's composed range of a triple click before a code block
		// ends at the start of the block's first line, in its shadow root,
		// after the line's hidden number.
		const before = new Text("Run make.");
		const code = new Text("make");
		const after = new Text("Then");
		const lineNumber = document.createElement("span");
		lineNumber.style.display = "none";
		lineNumber.append("1");
		const line = document.createElement("div");
		const token = document.createElement("span");
		token.append(code);
		line.append(token);
		const host = document.createElement("div");
		host.attachShadow({ mode: "open" }).append(lineNumber, line);
		const element = block(paragraph(before), host, paragraph(after));
		// Computed styles need the block in the document.
		document.body.append(element);
		expect(forkQuoteFromRange(span(before, 0, line, 0))).toMatchObject({
			quote: "Run make.",
			occurrence: 1,
		});
		expect(forkQuoteFromRange(span(code, 4, after, 4))).toMatchObject({
			quote: "Then",
		});
		expect(forkQuoteFromRange(span(before, 0, code, 1))).toBeUndefined();
		expect(forkQuoteFromRange(span(code, 3, after, 4))).toBeUndefined();
		element.remove();
	});

	it("quotes nothing outside one response block", () => {
		const one = new Text("One");
		const two = new Text("Two");
		const plain = new Text("Plain");
		document
			.createElement("div")
			.append(block(paragraph(one)), block(paragraph(two)), paragraph(plain));
		expect(forkQuoteFromRange(span(one, 0, two, 3))).toBeUndefined();
		expect(forkQuoteFromRange(span(plain, 0, plain, 5))).toBeUndefined();
	});

	it("quotes nothing for whitespace", () => {
		const text = new Text("One  two");
		block(paragraph(text));
		expect(forkQuoteFromRange(span(text, 3, text, 5))).toBeUndefined();
	});
});

describe("forkQuoteFromSelection", () => {
	it("quotes the document selection in a response block", () => {
		const text = new Text("Use staging.");
		const paragraph = document.createElement("p");
		paragraph.append(text);
		const element = document.createElement("div");
		element.dataset.forkSourceMessage = "7";
		element.dataset.forkSourcePart = "0";
		element.append(paragraph);
		document.body.append(element);
		const selection = window.getSelection();
		if (!selection) {
			throw new Error("no selection");
		}
		selection.setBaseAndExtent(text, 4, text, 11);
		expect(forkQuoteFromSelection(selection)).toEqual({
			source_message_id: 7,
			source_part_index: 0,
			quote: "staging",
			occurrence: 1,
		});
		selection.collapse(text, 4);
		expect(forkQuoteFromSelection(selection)).toBeUndefined();
		element.remove();
	});
});
