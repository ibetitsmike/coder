import { describe, expect, it } from "vitest";
import type { ChatMessage } from "#/api/typesGenerated";
import { MockChatMessage } from "#/testHelpers/chatEntities";
import {
	type ForkQuoteCandidate,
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
	const block = (...children: (Node | string)[]) => {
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
	// Quotes range with the text the browser gives for it, which is the
	// joined text of its nodes unless a rendered separator lies in it.
	const quoteOf = (range: StaticRange, selectedText?: string) => {
		if (selectedText !== undefined) {
			return forkQuoteFromRange(range, selectedText);
		}
		const live = document.createRange();
		live.setStart(range.startContainer, range.startOffset);
		live.setEnd(range.endContainer, range.endOffset);
		return forkQuoteFromRange(range, live.toString());
	};
	const findAgain = (root: Node, candidate?: ForkQuoteCandidate) =>
		findForkQuoteRange(
			root,
			candidate?.quote ?? "",
			candidate?.occurrence ?? 0,
		);

	it("tells a repeated span from the first one and finds it again", () => {
		const second = new Text("Use staging. again");
		const element = block(paragraph("Use staging. Then"), paragraph(second));
		const candidate = quoteOf(span(second, 0, second, 12));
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
		expect(quoteOf(span(first, 0, last, 0))).toMatchObject({
			quote: "Use staging. ",
			occurrence: 1,
		});
	});

	// Each case is the text Chromium gives for the selection of the real
	// Response component, where the separator is in no text node.
	it("quotes the browser's text across paragraphs and finds it again", () => {
		const first = new Text("One bold para.");
		const second = new Text("Second");
		const element = block(paragraph(first), "\n", paragraph(second));
		const candidate = quoteOf(
			span(first, 4, second, 6),
			"bold para.\n\nSecond",
		);
		expect(candidate).toMatchObject({
			quote: "bold para.\n\nSecond",
			occurrence: 1,
		});
		const range = findAgain(element, candidate);
		expect([
			range?.startContainer,
			range?.startOffset,
			range?.endContainer,
			range?.endOffset,
		]).toEqual([first, 4, second, 6]);
	});

	// An emoji is two UTF-16 units, as DOM offsets count them.
	it("quotes and finds an emoji in a quote across paragraphs", () => {
		const first = new Text("😀One");
		const second = new Text("Two");
		const element = block(paragraph(first), paragraph(second));
		const candidate = quoteOf(span(first, 0, second, 3), "😀One\n\nTwo");
		expect(candidate).toMatchObject({ quote: "😀One\n\nTwo", occurrence: 1 });
		const range = findAgain(element, candidate);
		expect([
			range?.startContainer,
			range?.startOffset,
			range?.endContainer,
			range?.endOffset,
		]).toEqual([first, 0, second, 3]);
	});

	it("counts a quote across paragraphs after an emoji", () => {
		const middle = new Text("Two One");
		const last = new Text("Two");
		const element = block(
			paragraph("😀 One"),
			paragraph(middle),
			paragraph(last),
		);
		const candidate = quoteOf(span(middle, 4, last, 3), "One\n\nTwo");
		expect(candidate).toMatchObject({ quote: "One\n\nTwo", occurrence: 2 });
		const range = findAgain(element, candidate);
		expect([
			range?.startContainer,
			range?.startOffset,
			range?.endContainer,
			range?.endOffset,
		]).toEqual([middle, 4, last, 3]);
	});

	it("quotes the browser's text across a line break and a soft wrap", () => {
		const hard = new Text("Hard line");
		const after = new Text("break");
		const soft = new Text("Soft\nwrap");
		const element = block(
			paragraph(hard, document.createElement("br"), after),
			paragraph(soft),
		);
		const lineBreak = quoteOf(span(hard, 0, after, 5), "Hard line\nbreak");
		expect(lineBreak?.quote).toBe("Hard line\nbreak");
		expect(findAgain(element, lineBreak)?.endContainer).toBe(after);
		const wrap = quoteOf(span(soft, 0, soft, 9), "Soft wrap");
		expect(wrap?.quote).toBe("Soft wrap");
		expect(findAgain(element, wrap)?.toString()).toBe("Soft\nwrap");
	});

	it("quotes the browser's text across table cells and rows", () => {
		const table = document.createElement("table");
		table.innerHTML =
			"<tbody><tr><td>c1</td><td>c2</td></tr><tr><td>d1</td><td>c1</td></tr></tbody>";
		const element = block(table);
		const [c1, c2, d1] = Array.from(
			table.querySelectorAll("td"),
			(cell) => cell.firstChild as Text,
		);
		const cells = quoteOf(span(c1, 0, c2, 2), "c1\tc2");
		expect(cells).toMatchObject({ quote: "c1\tc2", occurrence: 1 });
		expect(findAgain(element, cells)?.endContainer).toBe(c2);
		const rows = quoteOf(span(c2, 0, d1, 2), "c2\nd1");
		expect(rows).toMatchObject({ quote: "c2\nd1", occurrence: 1 });
		expect(findAgain(element, rows)?.startContainer).toBe(c2);
	});

	it("quotes the browser's text across code lines and finds it again", () => {
		const lines = ["  if x {", "    return", "  if x {"].map(
			(line) => new Text(line),
		);
		const host = document.createElement("div");
		host.attachShadow({ mode: "open" }).append(
			...lines.map((line) => {
				const element = document.createElement("div");
				element.append(line);
				return element;
			}),
		);
		const element = block(paragraph("if x {"), host);
		const candidate = quoteOf(
			span(lines[0], 0, lines[1], 10),
			"  if x {\n    return",
		);
		expect(candidate).toMatchObject({
			quote: "  if x {\n    return",
			occurrence: 1,
		});
		const range = findAgain(element, candidate);
		expect([
			range?.startContainer,
			range?.startOffset,
			range?.endContainer,
			range?.endOffset,
		]).toEqual([lines[0], 0, lines[1], 10]);
		expect(quoteOf(span(lines[2], 2, lines[2], 8))?.occurrence).toBe(3);
	});

	it("quotes nothing when the browser's text is not the selected text", () => {
		const text = new Text("Use staging. Then");
		block(paragraph(text));
		expect(quoteOf(span(text, 0, text, 12), "Use staging!")).toBeUndefined();
		expect(quoteOf(span(text, 0, text, 12), "Use staging. T")).toBeUndefined();
	});

	it("quotes nothing that the jump would find elsewhere exactly", () => {
		const list = document.createElement("ul");
		list.innerHTML = "<li>c1</li><li>c2</li>";
		const [one, two] = Array.from(
			list.querySelectorAll("li"),
			(item) => item.firstChild as Text,
		);
		const code = new Text("c1\nc2");
		block(list, codeBlock(code));
		// The code block's text holds the browser's text for the list.
		expect(quoteOf(span(one, 0, two, 2), "c1\nc2")).toBeUndefined();
		expect(quoteOf(span(code, 0, code, 5))).toMatchObject({
			quote: "c1\nc2",
			occurrence: 1,
		});
	});

	it("still finds quotes stored as joined text nodes", () => {
		const table = document.createElement("table");
		table.innerHTML = "<tbody><tr><td>c1</td><td>c2</td></tr></tbody>";
		const element = block(table, paragraph("bold para."), paragraph("Second"));
		expect(findForkQuoteRange(element, "c1c2", 1)?.toString()).toBe("c1c2");
		expect(findForkQuoteRange(element, "bold para.Second", 1)?.toString()).toBe(
			"bold para.Second",
		);
	});

	it("keeps the indentation and line end of a code selection and finds it again", () => {
		const code = new Text("return a\n  return a\n}");
		const element = block(paragraph("Then:"), codeBlock(code));
		const candidate = quoteOf(span(code, 9, code, 20));
		expect(candidate).toEqual({
			source_message_id: 7,
			source_part_index: 2,
			quote: "  return a\n",
			occurrence: 1,
		});
		const range = findAgain(element, candidate);
		expect({
			container: range?.startContainer,
			offset: range?.startOffset,
			text: range?.toString(),
		}).toEqual({ container: code, offset: 9, text: "  return a\n" });
	});

	it("counts overlapping matches as findForkQuoteRange does", () => {
		const text = new Text("aaa");
		block(paragraph(text));
		expect(quoteOf(span(text, 1, text, 3))).toMatchObject({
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
		const candidate = quoteOf(span(after, 0, after, 9));
		expect(candidate?.occurrence).toBe(3);
		expect(
			findForkQuoteRange(element, "Run make.", candidate?.occurrence ?? 0)
				?.startContainer,
		).toBe(after);
	});

	it("quotes a selection inside a code block", () => {
		const code = new Text("Run make. twice");
		block(paragraph("Run make."), codeBlock(code));
		expect(quoteOf(span(code, 0, code, 9))).toMatchObject({
			quote: "Run make.",
			occurrence: 2,
		});
	});

	it("quotes nothing across a code block's edge", () => {
		const before = new Text("Run make.");
		const code = new Text("make");
		const after = new Text("Then");
		block(paragraph(before), codeBlock(code), paragraph(after));
		expect(quoteOf(span(before, 0, code, 2), "Run make.\nma")).toBeUndefined();
		expect(
			quoteOf(span(before, 0, after, 4), "Run make.\nmake\nThen"),
		).toBeUndefined();
	});

	it("quotes nothing through a code block that ends the selection", () => {
		const before = new Text("Run make.");
		const after = new Text("Then");
		const host = codeBlock(new Text("make"));
		const element = block(paragraph(before), host, paragraph(after));
		// The browser ends a selection at a block's boundary or at the start
		// of the next paragraph; both hold the whole code block.
		expect(
			quoteOf(span(before, 0, element, 2), "Run make.\nmake"),
		).toBeUndefined();
		expect(
			quoteOf(span(before, 0, after, 0), "Run make.\nmake\n"),
		).toBeUndefined();
		// Up to the code block, into its host as a triple click ends, or
		// from just after it, the quote stands.
		expect(quoteOf(span(before, 0, element, 1))).toMatchObject({
			quote: "Run make.",
		});
		expect(quoteOf(span(before, 0, host, 0))).toMatchObject({
			quote: "Run make.",
		});
		expect(quoteOf(span(element, 2, after, 4))).toMatchObject({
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
		expect(quoteOf(span(before, 0, line, 0), "Run make.\n")).toMatchObject({
			quote: "Run make.\n",
			occurrence: 1,
		});
		expect(quoteOf(span(code, 4, after, 4), "\nThen")).toMatchObject({
			quote: "\nThen",
		});
		expect(quoteOf(span(before, 0, code, 1), "Run make.\nm")).toBeUndefined();
		expect(quoteOf(span(code, 3, after, 4), "e\nThen")).toBeUndefined();
		element.remove();
	});

	it("quotes nothing outside one response block", () => {
		const one = new Text("One");
		const two = new Text("Two");
		const plain = new Text("Plain");
		document
			.createElement("div")
			.append(block(paragraph(one)), block(paragraph(two)), paragraph(plain));
		expect(quoteOf(span(one, 0, two, 3))).toBeUndefined();
		expect(quoteOf(span(plain, 0, plain, 5))).toBeUndefined();
	});

	it("quotes nothing for whitespace", () => {
		const text = new Text("One  two");
		block(paragraph(text));
		expect(quoteOf(span(text, 3, text, 5))).toBeUndefined();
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
