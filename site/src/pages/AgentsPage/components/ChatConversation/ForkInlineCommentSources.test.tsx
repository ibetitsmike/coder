import { fireEvent, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type React from "react";
import { QueryClientProvider } from "react-query";
import { defaultUrlTransform } from "streamdown";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ChatMessage, Experiment } from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { MockChatMessage } from "#/testHelpers/chatEntities";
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
import {
	flushLayout,
	setupMessageScrollerLayout,
} from "#/testHelpers/messageScrollerLayout";
import {
	createPreferenceSeededQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import { MessageScroller } from "#/vendor/message-scroller";
import { ConversationTimeline } from "./ConversationTimeline";
import {
	ForkInlineCommentSourcesProvider,
	ForkResponseSource,
} from "./ForkInlineCommentSources";
import { deriveMessageDisplayState } from "./messageHelpers";
import {
	parseMessageContent,
	parseMessagesWithMergedTools,
} from "./messageParsing";
import {
	buildLiveStatus,
	buildQuestionTimelineArgs,
	MockCollapsedStepsPreferences,
	MockTextBeforeSecondStepMessage,
	MockWorkingMessages,
	pinFixtureClock,
} from "./storyFixtures";
import { UserMessageContent } from "./UserMessageContent";

const dashboard = {
	entitlements: MockEntitlements,
	experiments: ["fork-versioned-parts" as const],
	appearance: MockAppearanceConfig,
	buildInfo: MockBuildInfo,
	organizations: [MockDefaultOrganization],
	showOrganizations: false,
	canViewOrganizationSettings: false,
};

const [sourcePart] = MockInlineCommentSource.content ?? [];
const sourceText = sourcePart?.type === "text" ? sourcePart.text : "";

// Renders the source reply's tagged block the way MessageBlocks does, then the
// user message of comments, so a jump can find the quote.
const renderTimeline = ({
	renderedSource = <p>{sourceText}</p>,
	isSourceRendered = true,
	experiments = dashboard.experiments,
}: {
	renderedSource?: React.ReactNode;
	isSourceRendered?: boolean;
	experiments?: Experiment[];
} = {}) => {
	const scrollToMessage = vi.fn(() => true);
	const [sourceEntry] = parseMessagesWithMergedTools([MockInlineCommentSource]);
	const [block] = sourceEntry.parsed.blocks;
	const parsed = parseMessageContent(MockInlineComments.content);
	const { container } = renderComponent(
		<DashboardContext.Provider value={{ ...dashboard, experiments }}>
			<ForkInlineCommentSourcesProvider
				entries={[{ message: MockInlineCommentSource }]}
				scrollToMessage={scrollToMessage}
			>
				{isSourceRendered && (
					<div data-message-id="message:7:1">
						<ForkResponseSource block={block}>
							{renderedSource}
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
	return { scrollToMessage, container };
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

	it("clears the last quote when the next occurrence is gone", async () => {
		const { scrollToMessage } = renderTimeline({
			renderedSource: <p>Use staging. Only once now.</p>,
		});

		const [first, second] = screen.getAllByRole("button", {
			name: "Go to quote",
		});
		await userEvent.click(first);
		expect(window.getSelection()?.toString()).toBe("Use staging.");
		// A bare click keeps the selection that a pointer press would move.
		fireEvent.click(second);

		expect(scrollToMessage).toHaveBeenCalledWith(
			"message:7:1",
			expect.anything(),
		);
		expect(window.getSelection()?.toString()).toBe("");
	});

	it("counts no match that crosses into code", async () => {
		// The text after the first "Use " renders in a code viewer's shadow
		// root, where a range from the prose can't reach.
		const attachCode = (host: HTMLDivElement | null) => {
			if (host && !host.shadowRoot) {
				host.attachShadow({ mode: "open" }).textContent = "staging.";
			}
		};
		const { scrollToMessage } = renderTimeline({
			renderedSource: (
				<>
					<p>Use </p>
					<div ref={attachCode} />
					<p>Use staging.</p>
				</>
			),
		});

		const [first, second] = screen.getAllByRole("button", {
			name: "Go to quote",
		});
		await userEvent.click(first);
		expect(window.getSelection()?.toString()).toBe("Use staging.");
		fireEvent.click(second);

		expect(scrollToMessage).toHaveBeenLastCalledWith(
			"message:7:1",
			expect.anything(),
		);
		expect(window.getSelection()?.rangeCount).toBe(0);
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

	it("shows a comment on an unloaded message without a jump", () => {
		renderTimeline();

		// Message 99 is not among the loaded messages.
		expect(screen.getByText("Restart the server.")).toBeInTheDocument();
		expect(screen.getByText("Is that safe?")).toBeInTheDocument();
		expect(screen.getAllByRole("button", { name: "Go to quote" })).toHaveLength(
			2,
		);
	});

	it("tags no reply and shows no jump with the experiment off", () => {
		const { container } = renderTimeline({ experiments: [] });

		expect(
			container.querySelector("[data-fork-source-message]"),
		).not.toBeInTheDocument();
		expect(
			screen.queryByRole("button", { name: "Go to quote" }),
		).not.toBeInTheDocument();
		expect(screen.getByText(/First fallback text\./)).toBeInTheDocument();
	});
});

// The turn ends, so its steps and the text between them fold into one block.
const mockCommentedTurn: ChatMessage[] = [
	...MockWorkingMessages.slice(0, 3),
	MockTextBeforeSecondStepMessage,
	...MockWorkingMessages.slice(4),
	{
		...MockChatMessage,
		id: 7,
		content: [
			{
				type: "text",
				text: "Comment fallback text.",
				kind: "inline-comment",
				kind_version: 1,
				payload: {
					source_message_id: MockTextBeforeSecondStepMessage.id,
					source_part_index: 0,
					occurrence: 1,
					quote: "The first check passed.",
					comment: "Which check?",
				},
				origin: "user",
			},
		],
	},
];

describe("ForkInlineCommentList in the timeline", () => {
	setupMessageScrollerLayout({ rowHeight: () => 300 });
	beforeEach(() => pinFixtureClock());

	it("scrolls to the collapsed working block that holds the quote", async () => {
		renderComponent(
			<DashboardContext.Provider value={dashboard}>
				<QueryClientProvider
					client={createPreferenceSeededQueryClient(
						MockCollapsedStepsPreferences,
					)}
				>
					<MessageScroller.Provider autoScroll defaultScrollPosition="end">
						<MessageScroller.Root>
							<MessageScroller.Viewport>
								<MessageScroller.Content>
									<ConversationTimeline
										organizationId="organization-id"
										urlTransform={defaultUrlTransform}
										mcpServers={[]}
										streamTools={[]}
										liveStatus={buildLiveStatus()}
										subagentStatusOverrides={new Map()}
										subagentTitles={new Map()}
										subagentVariants={new Map()}
										{...buildQuestionTimelineArgs(mockCommentedTurn)}
										chatStatus={null}
										hasMoreMessages={false}
										isChatCompleted
										showDesktopPreviews={false}
										hasActiveStream={false}
										isAwaitingFirstStreamChunk={false}
										onSendAskUserQuestionResponse={vi.fn()}
									/>
								</MessageScroller.Content>
							</MessageScroller.Viewport>
						</MessageScroller.Root>
					</MessageScroller.Provider>
				</QueryClientProvider>
			</DashboardContext.Provider>,
		);
		await flushLayout();
		screen.getByRole("button", { name: /^Worked for/, expanded: false });
		const scrollTo = vi.mocked(Element.prototype.scrollTo);
		scrollTo.mockClear();

		await userEvent.click(screen.getByRole("button", { name: "Go to quote" }));

		expect(scrollTo).toHaveBeenCalledWith(
			expect.objectContaining({ behavior: "smooth" }),
		);
	});
});
