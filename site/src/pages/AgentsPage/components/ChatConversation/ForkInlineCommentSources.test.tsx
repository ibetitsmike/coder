import { screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { defaultUrlTransform } from "streamdown";
import { afterEach, describe, expect, it, vi } from "vitest";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import {
	MockInlineCommentSource,
	MockInlineComments,
} from "#/testHelpers/forkVersionedParts";
import { renderComponent } from "#/testHelpers/renderHelpers";
import {
	ForkInlineCommentSourcesProvider,
	ForkResponseSource,
} from "./ForkInlineCommentSources";
import { deriveMessageDisplayState } from "./messageHelpers";
import {
	parseMessageContent,
	parseMessagesWithMergedTools,
} from "./messageParsing";
import { UserMessageContent } from "./UserMessageContent";

const [sourcePart] = MockInlineCommentSource.content ?? [];
const sourceText = sourcePart?.type === "text" ? sourcePart.text : "";

// Renders the source reply's tagged block the way MessageBlocks does, then the
// user message of comments, so a jump can find the quote.
const renderTimeline = ({
	renderedSource = sourceText,
	isSourceRendered = true,
}: {
	renderedSource?: string;
	isSourceRendered?: boolean;
} = {}) => {
	const scrollToMessage = vi.fn(() => true);
	const [sourceEntry] = parseMessagesWithMergedTools([MockInlineCommentSource]);
	const [block] = sourceEntry.parsed.blocks;
	const parsed = parseMessageContent(MockInlineComments.content);
	renderComponent(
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
			<ForkInlineCommentSourcesProvider
				entries={[{ message: MockInlineCommentSource }]}
				scrollToMessage={scrollToMessage}
			>
				{isSourceRendered && (
					<div data-message-id="message:7:1">
						<ForkResponseSource block={block}>
							<p>{renderedSource}</p>
						</ForkResponseSource>
					</div>
				)}
				<UserMessageContent
					displayState={deriveMessageDisplayState({
						message: MockInlineComments,
						parsed,
						hideActions: false,
						hasActiveStream: false,
						isAwaitingFirstStreamChunk: false,
					})}
					markdown={parsed.markdown}
					isEditing={false}
					onImageClick={vi.fn()}
					onTextFileClick={vi.fn()}
					urlTransform={defaultUrlTransform}
				/>
			</ForkInlineCommentSourcesProvider>
		</DashboardContext.Provider>,
	);
	return { scrollToMessage };
};

afterEach(() => {
	window.getSelection()?.removeAllRanges();
});

describe("ForkInlineCommentList", () => {
	it("scrolls to the reply's row and selects the repeated quote", async () => {
		const { scrollToMessage } = renderTimeline();

		const [, second] = screen.getAllByRole("button", { name: "Go to quote" });
		await userEvent.click(second);

		expect(scrollToMessage).toHaveBeenCalledWith(
			"message:7:1",
			expect.anything(),
		);
		const selection = window.getSelection();
		expect(selection?.toString()).toBe("Use staging.");
		expect(selection?.getRangeAt(0).startOffset).toBe(
			sourceText.indexOf("Use staging.", 1),
		);
	});

	it("lands on the reply without a selection when the occurrence is gone", async () => {
		const { scrollToMessage } = renderTimeline({
			renderedSource: "Use staging. Only once now.",
		});

		const [, second] = screen.getAllByRole("button", { name: "Go to quote" });
		await userEvent.click(second);

		expect(scrollToMessage).toHaveBeenCalledWith(
			"message:7:1",
			expect.anything(),
		);
		expect(window.getSelection()?.toString()).toBe("");
	});

	it("scrolls to the message when its reply is not rendered", async () => {
		const { scrollToMessage } = renderTimeline({ isSourceRendered: false });

		const [first] = screen.getAllByRole("button", { name: "Go to quote" });
		await userEvent.click(first);

		expect(scrollToMessage).toHaveBeenCalledWith(
			"message:7",
			expect.anything(),
		);
		expect(window.getSelection()?.toString()).toBe("");
	});
});
