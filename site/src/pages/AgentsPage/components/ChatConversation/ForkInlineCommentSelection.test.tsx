import { act, fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import {
	MockInlineCommentPayload,
	MockInlineCommentSource,
} from "#/testHelpers/forkVersionedParts";
import { ForkInlineCommentSelection } from "./ForkInlineCommentSelection";

const [sourcePart] = MockInlineCommentSource.content ?? [];
const sourceText = sourcePart?.type === "text" ? sourcePart.text : "";
const otherText = "Deploy on Friday.";

const renderReplies = () => {
	const addInlineComment = vi.fn();
	render(
		<DashboardContext.Provider
			value={{
				entitlements: MockEntitlements,
				experiments: ["fork-versioned-parts"],
				appearance: MockAppearanceConfig,
				buildInfo: MockBuildInfo,
				organizations: [MockDefaultOrganization],
				showOrganizations: false,
				canViewOrganizationSettings: false,
			}}
		>
			<ForkInlineCommentSelection
				chatInputRef={{ current: { addInlineComment } }}
			/>
			<div
				data-fork-source-message={MockInlineCommentSource.id}
				data-fork-source-part={0}
			>
				<p>{sourceText}</p>
			</div>
			<div data-fork-source-message={9} data-fork-source-part={2}>
				<p>{otherText}</p>
			</div>
		</DashboardContext.Provider>,
	);
	return { addInlineComment };
};

const textNode = (text: string) => {
	const node = screen.getByText(text, {
		normalizer: (value) => value,
	}).firstChild;
	if (!node) {
		throw new Error(`no text node for ${text}`);
	}
	return node;
};

/**
 * Selects quote in the paragraph that shows text, as a user would, and
 * waits for jsdom to report it. A second, synthetic report could land
 * after the frame that read the first one and schedule a frame that
 * holdFrames cannot hold.
 */
const select = async (text: string, quote: string, fromIndex = 0) => {
	const node = textNode(text);
	const start = text.indexOf(quote, fromIndex);
	await act(async () => {
		const reported = new Promise((resolve) =>
			document.addEventListener("selectionchange", resolve, { once: true }),
		);
		document
			.getSelection()
			?.setBaseAndExtent(node, start, node, start + quote.length);
		await reported;
	});
};

/** Holds animation frames until release runs the ones not cancelled. */
const holdFrames = () => {
	const frames = new Map<number, FrameRequestCallback>();
	let nextId = 1;
	const scheduled = vi
		.spyOn(window, "requestAnimationFrame")
		.mockImplementation((callback) => {
			frames.set(nextId, callback);
			return nextId++;
		});
	const cancelled = vi
		.spyOn(window, "cancelAnimationFrame")
		.mockImplementation((id) => {
			frames.delete(id);
		});
	const release = () => {
		act(() => {
			scheduled.mockRestore();
			cancelled.mockRestore();
			const callbacks = [...frames.values()];
			frames.clear();
			for (const callback of callbacks) {
				callback(0);
			}
		});
	};
	return { scheduled, release };
};

const writeComment = async (comment: string) => {
	const user = userEvent.setup();
	await user.type(screen.getByPlaceholderText("Add a comment..."), comment);
	await user.keyboard("{Enter}");
};

beforeAll(() => {
	Object.defineProperty(Range.prototype, "getBoundingClientRect", {
		configurable: true,
		value: () => new DOMRect(0, 0, 1, 16),
	});
});

afterEach(() => {
	vi.restoreAllMocks();
});

describe("ForkInlineCommentSelection", () => {
	it("comments on the selected occurrence of a repeated span", async () => {
		const { addInlineComment } = renderReplies();
		await select(sourceText, "Use staging.", 1);

		// A click keeps the selection that userEvent's pointer would clear.
		fireEvent.click(await screen.findByRole("button", { name: "Comment" }));
		await writeComment("And here?");

		expect(addInlineComment.mock.calls).toEqual([
			[{ ...MockInlineCommentPayload, occurrence: 2, comment: "And here?" }],
		]);
	});

	it("leaves the selection and focus to a native copy while Comment shows", async () => {
		renderReplies();
		await select(otherText, "Deploy");
		await screen.findByRole("button", { name: "Comment" });

		const isCopyAllowed = fireEvent.copy(textNode(otherText));
		expect({
			isCopyAllowed,
			selected: document.getSelection()?.toString(),
			focused: document.activeElement,
		}).toEqual({
			isCopyAllowed: true,
			selected: "Deploy",
			focused: document.body,
		});
	});

	it("adds comments across replies in the order they were made", async () => {
		const { addInlineComment } = renderReplies();
		await select(sourceText, "Use staging.");
		fireEvent.click(await screen.findByRole("button", { name: "Comment" }));
		await writeComment("Why not prod?");
		await select(otherText, "Friday");
		fireEvent.click(await screen.findByRole("button", { name: "Comment" }));
		await writeComment("Too late?");

		expect(addInlineComment.mock.calls).toEqual([
			[MockInlineCommentPayload],
			[
				{
					source_message_id: 9,
					source_part_index: 2,
					occurrence: 1,
					quote: "Friday",
					comment: "Too late?",
				},
			],
		]);
	});

	it("keeps the quote when a tap clears the selection", async () => {
		const { addInlineComment } = renderReplies();
		await select(otherText, "Deploy");
		fireEvent.pointerDown(
			await screen.findByRole("button", { name: "Comment" }),
			{ pointerType: "touch" },
		);
		act(() => {
			document.getSelection()?.removeAllRanges();
			document.dispatchEvent(new Event("selectionchange"));
		});
		await writeComment("Which env?");

		expect(addInlineComment.mock.calls).toEqual([
			[
				{
					source_message_id: 9,
					source_part_index: 2,
					occurrence: 1,
					quote: "Deploy",
					comment: "Which env?",
				},
			],
		]);
	});

	it("reads a dragged selection once a frame", async () => {
		const { addInlineComment } = renderReplies();
		const node = textNode(otherText);
		const selection = window.getSelection();
		const frames = holdFrames();
		const reads = vi.spyOn(document, "getSelection");
		await act(async () => {
			// A drag that grows the selection from "D" to "Deploy" in one frame.
			for (let end = 1; end <= "Deploy".length; end++) {
				selection?.setBaseAndExtent(node, 0, node, end);
				document.dispatchEvent(new Event("selectionchange"));
			}
			// jsdom fires its own selectionchange events in a later task.
			await new Promise((resolve) => setTimeout(resolve, 0));
		});
		const dragReads = reads.mock.calls.length;
		const scheduled = frames.scheduled.mock.calls.length;
		frames.release();
		const frameReads = reads.mock.calls.length;
		reads.mockRestore();
		expect({ dragReads, scheduled, frameReads }).toEqual({
			dragReads: 0,
			scheduled: 1,
			frameReads: 1,
		});

		fireEvent.click(await screen.findByRole("button", { name: "Comment" }));
		await writeComment("Which env?");
		expect(addInlineComment.mock.calls).toEqual([
			[
				{
					source_message_id: 9,
					source_part_index: 2,
					occurrence: 1,
					quote: "Deploy",
					comment: "Which env?",
				},
			],
		]);
	});

	it("quotes the selection a press ends before it is reported", async () => {
		const { addInlineComment } = renderReplies();
		await select(otherText, "Deploy");
		const button = await screen.findByRole("button", { name: "Comment" });
		const node = screen.getByText(otherText).firstChild;
		if (!node) {
			throw new Error("no text node");
		}
		// The drag grows the selection and the press lands before the
		// browser reports the change.
		document
			.getSelection()
			?.setBaseAndExtent(node, 0, node, "Deploy on".length);
		fireEvent.pointerDown(button, { pointerType: "touch" });
		fireEvent.click(button);
		await writeComment("Which day?");

		expect(addInlineComment.mock.calls).toEqual([
			[
				{
					source_message_id: 9,
					source_part_index: 2,
					occurrence: 1,
					quote: "Deploy on",
					comment: "Which day?",
				},
			],
		]);
	});

	it("drops the quote when the selection grows past the reply before the frame", async () => {
		const { addInlineComment } = renderReplies();
		await select(otherText, "Deploy");
		const button = await screen.findByRole("button", { name: "Comment" });
		const frames = holdFrames();
		act(() => {
			// The drag extends into the earlier reply, and the press lands
			// before the frame that reads it.
			document
				.getSelection()
				?.setBaseAndExtent(
					textNode(otherText),
					"Deploy".length,
					textNode(sourceText),
					0,
				);
			document.dispatchEvent(new Event("selectionchange"));
		});
		fireEvent.pointerDown(button, { pointerType: "mouse" });
		fireEvent.click(button);
		frames.release();

		await select(otherText, "Friday");
		fireEvent.click(await screen.findByRole("button", { name: "Comment" }));
		await writeComment("Too late?");
		expect(addInlineComment.mock.calls).toEqual([
			[
				{
					source_message_id: 9,
					source_part_index: 2,
					occurrence: 1,
					quote: "Friday",
					comment: "Too late?",
				},
			],
		]);
	});

	it("keeps the quote when a tap collapses the selection before the frame", async () => {
		const { addInlineComment } = renderReplies();
		await select(otherText, "Deploy");
		const button = await screen.findByRole("button", { name: "Comment" });
		const frames = holdFrames();
		act(() => {
			document.getSelection()?.collapse(textNode(otherText), 0);
			document.dispatchEvent(new Event("selectionchange"));
		});
		fireEvent.pointerDown(button, { pointerType: "touch" });
		fireEvent.click(button);
		frames.release();
		await writeComment("Which env?");

		expect(addInlineComment.mock.calls).toEqual([
			[
				{
					source_message_id: 9,
					source_part_index: 2,
					occurrence: 1,
					quote: "Deploy",
					comment: "Which env?",
				},
			],
		]);
	});

	it("reads no selection while writing or after a cancel", async () => {
		const { addInlineComment } = renderReplies();
		await select(otherText, "Deploy");
		fireEvent.click(await screen.findByRole("button", { name: "Comment" }));
		const input = screen.getByPlaceholderText("Add a comment...");
		await userEvent.setup().type(input, "No");
		const reads = vi.spyOn(document, "getSelection");
		act(() => {
			// Typing moves the selection, and Escape lands in the same frame.
			document.dispatchEvent(new Event("selectionchange"));
			fireEvent.keyDown(input, { key: "Escape" });
		});
		await act(
			() => new Promise((resolve) => requestAnimationFrame(() => resolve(0))),
		);

		expect(reads).not.toHaveBeenCalled();
		reads.mockRestore();
		expect(addInlineComment).not.toHaveBeenCalled();
	});

	it("adds nothing when the comment is cancelled", async () => {
		const { addInlineComment } = renderReplies();
		await select(otherText, "Deploy");
		fireEvent.click(await screen.findByRole("button", { name: "Comment" }));
		const user = userEvent.setup();
		await user.type(screen.getByPlaceholderText("Add a comment..."), "No");
		await user.keyboard("{Escape}");

		expect(addInlineComment).not.toHaveBeenCalled();
	});
});
