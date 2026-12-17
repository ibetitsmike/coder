import { act, fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeAll, describe, expect, it, vi } from "vitest";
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

/** Selects quote in the paragraph that shows text, as a user would. */
const select = (text: string, quote: string, fromIndex = 0) => {
	const node = screen.getByText(text, {
		normalizer: (value) => value,
	}).firstChild;
	if (!node) {
		throw new Error(`no text node for ${text}`);
	}
	const start = text.indexOf(quote, fromIndex);
	act(() => {
		document
			.getSelection()
			?.setBaseAndExtent(node, start, node, start + quote.length);
		document.dispatchEvent(new Event("selectionchange"));
	});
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

describe("ForkInlineCommentSelection", () => {
	it("comments on the selected occurrence of a repeated span", async () => {
		const { addInlineComment } = renderReplies();
		select(sourceText, "Use staging.", 1);

		// A click keeps the selection that userEvent's pointer would clear.
		fireEvent.click(await screen.findByRole("button", { name: "Comment" }));
		await writeComment("And here?");

		expect(addInlineComment.mock.calls).toEqual([
			[{ ...MockInlineCommentPayload, occurrence: 2, comment: "And here?" }],
		]);
	});

	it("adds comments across replies in the order they were made", async () => {
		const { addInlineComment } = renderReplies();
		select(sourceText, "Use staging.");
		fireEvent.click(await screen.findByRole("button", { name: "Comment" }));
		await writeComment("Why not prod?");
		select(otherText, "Friday");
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
		select(otherText, "Deploy");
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

	it("adds nothing when the comment is cancelled", async () => {
		const { addInlineComment } = renderReplies();
		select(otherText, "Deploy");
		fireEvent.click(await screen.findByRole("button", { name: "Comment" }));
		const user = userEvent.setup();
		await user.type(screen.getByPlaceholderText("Add a comment..."), "No");
		await user.keyboard("{Escape}");

		expect(addInlineComment).not.toHaveBeenCalled();
	});
});
