import { renderHook, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryRouter, RouterProvider } from "react-router";
import { defaultUrlTransform } from "streamdown";
import { describe, expect, it, vi } from "vitest";
import type { ChatMessage, Experiment } from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import {
	MockFamilyMessage,
	MockFamilyMessageSenderId,
} from "#/testHelpers/forkFamilyMessages";
import {
	forkSplitEnvelope,
	MockAgentFamilyMessage,
	MockAgentOriginAnswer,
	MockAttachmentBeforeAnswer,
	MockAutomationWithEvent,
	MockDeclinedAnswer,
	MockEnvelopeLookalike,
	MockInlineComment,
	MockInlineCommentBeforeAnswer,
	MockInlineComments,
	MockInlineCommentWithCodeNote,
	MockInlineCommentWithNote,
	MockLegacyAnswer,
	MockMismatchedAnswer,
	MockMixedOriginAnswer,
	MockPlainAnswer,
	MockSecretAnswer,
	MockTextBeforeAnswer,
	MockTwoVersionedParts,
	MockUnknownOriginAnswer,
	MockUnknownVersionAnswer,
} from "#/testHelpers/forkVersionedParts";
import { renderComponent } from "#/testHelpers/renderHelpers";
import { useAttachmentGallery } from "../attachmentGallery";
import { getAsyncAnswerPrefix } from "../ChatElements/tools/asyncAnswer";
import { useForkFamilyMessage } from "./ForkFamilyMessageHeader";
import {
	deriveMessageDisplayState,
	type UserInlineRenderBlock,
} from "./messageHelpers";
import { parseMessageContent } from "./messageParsing";
import { UserMessageContent } from "./UserMessageContent";

const WithExperiments: React.FC<
	React.PropsWithChildren<{ experiments: Experiment[] }>
> = ({ children, experiments }) => (
	<DashboardContext.Provider
		value={{
			entitlements: MockEntitlements,
			experiments,
			appearance: MockAppearanceConfig,
			buildInfo: MockBuildInfo,
			organizations: [MockDefaultOrganization],
			showOrganizations: false,
			canViewOrganizationSettings: false,
		}}
	>
		{children}
	</DashboardContext.Provider>
);

const WithFamilyMessages: React.FC<React.PropsWithChildren> = ({
	children,
}) => (
	<WithExperiments experiments={["fork-family-messages"]}>
		{children}
	</WithExperiments>
);

describe("UserMessageContent family messages", () => {
	it("opens the sender chat from a family message's header", async () => {
		const parsed = parseMessageContent(MockFamilyMessage.content);
		const { result: gallery } = renderHook(useAttachmentGallery);
		const router = createMemoryRouter(
			[
				{
					path: "/agents/:agentId",
					element: (
						<UserMessageContent
							attachmentGallery={gallery.current}
							displayState={deriveMessageDisplayState({
								message: MockFamilyMessage,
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
					),
				},
			],
			{ initialEntries: ["/agents/recipient-chat"] },
		);
		renderComponent(
			<WithFamilyMessages>
				<RouterProvider router={router} />
			</WithFamilyMessages>,
		);

		await userEvent.click(screen.getByRole("link", { name: "Review the API" }));

		expect(router.state.location.pathname).toBe(
			`/agents/${MockFamilyMessageSenderId}`,
		);
	});

	it("does not read a family message body as an async answer", () => {
		const body = `${getAsyncAnswerPrefix("question")}Backend first.`;
		const splitAsyncAnswer = vi.fn();
		const { result } = renderHook(
			() =>
				useForkFamilyMessage(
					[
						{
							type: "response",
							text: `<agent-message from_chat_id="${MockFamilyMessageSenderId}" from_title="Sender">\nPreamble.\n\n${body}\n</agent-message>`,
						},
					],
					splitAsyncAnswer,
					{
						origin: undefined,
						origins: [],
						mayBeFamilyMessage: true,
						payload: undefined,
					},
				),
			{ wrapper: WithFamilyMessages },
		);

		expect(splitAsyncAnswer).not.toHaveBeenCalled();
		expect(result.current.isAsyncAnswer).toBe(false);
		expect(result.current.blocks).toEqual([{ type: "response", text: body }]);
	});
});

// Reads a message the way UserMessageContent does and reports whether its
// text would be split as an answer or shown as a family message.
const readUserMessage = (
	message: ChatMessage,
	experiments: Experiment[] = ["fork-versioned-parts", "fork-family-messages"],
) => {
	const displayState = deriveMessageDisplayState({
		message,
		parsed: parseMessageContent(message.content),
		hideActions: false,
		hasActiveStream: false,
		isAwaitingFirstStreamChunk: false,
	});
	const splitAsyncAnswer = vi.fn(
		(blocks: readonly UserInlineRenderBlock[]) => ({
			isAsyncAnswer: true,
			blocks,
		}),
	);
	const { result } = renderHook(
		() =>
			useForkFamilyMessage(
				displayState.userInlineContent,
				splitAsyncAnswer,
				displayState.forkParts,
			),
		{
			wrapper: ({ children }) => (
				<WithExperiments experiments={experiments}>{children}</WithExperiments>
			),
		},
	);
	return { result: result.current, splitAsyncAnswer, displayState };
};

// Joins the text of every response block, to count how often a text shows.
const blockText = (blocks: readonly UserInlineRenderBlock[]): string =>
	blocks.map((block) => (block.type === "response" ? block.text : "")).join("");

const countOf = (text: string, part: string): number =>
	text.split(part).length - 1;

describe("useForkFamilyMessage versioned parts", () => {
	it.each([
		["a plain answer", MockPlainAnswer, "Use the payload body."],
		[
			"a secret answer",
			MockSecretAnswer,
			"Secret answer given. The value is stored outside the chat.",
		],
		["a declined answer", MockDeclinedAnswer, "Declined to answer."],
		[
			"an answer after an attachment",
			MockAttachmentBeforeAnswer,
			"Use the payload body.",
		],
	] as const)("reads %s from its payload", (_, message, body) => {
		const { result, splitAsyncAnswer } = readUserMessage(message);

		expect(splitAsyncAnswer).not.toHaveBeenCalled();
		expect(result.isAsyncAnswer).toBe(true);
		expect(result.label).toBeUndefined();
		expect(blockText(result.blocks)).toBe(body);
		expect(blockText(result.blocks)).not.toMatch(/report|text body/);
	});

	it("reads an inline comment from its payload", () => {
		const { result, splitAsyncAnswer } = readUserMessage(MockInlineComment);

		expect(splitAsyncAnswer).not.toHaveBeenCalled();
		expect(result.isAsyncAnswer).toBe(false);
		expect(result.label).toBe("Comment on a quote");
		expect(result.comments).toEqual([
			expect.objectContaining({
				quote: "Use staging.",
				comment: "Why not prod?",
			}),
		]);
		// An empty block keeps the body from falling back to the whole text.
		expect(result.blocks).toEqual([{ type: "response", text: "" }]);
	});

	it("reads several inline comments in the order they were sent", () => {
		const { result, splitAsyncAnswer } = readUserMessage(MockInlineComments);

		expect(splitAsyncAnswer).not.toHaveBeenCalled();
		expect(result.label).toBe("Comments on quotes");
		expect(
			result.comments?.map(({ source_message_id, occurrence, comment }) => ({
				source_message_id,
				occurrence,
				comment,
			})),
		).toEqual([
			{ source_message_id: 7, occurrence: 1, comment: "Why not prod?" },
			{ source_message_id: 7, occurrence: 2, comment: "And this one?" },
			{ source_message_id: 99, occurrence: 1, comment: "Is that safe?" },
		]);
		expect(blockText(result.blocks)).not.toContain("fallback text");
	});

	it("keeps the note after an inline comment as the body", () => {
		const { result } = readUserMessage(MockInlineCommentWithNote);

		expect(result.comments).toHaveLength(1);
		expect(blockText(result.blocks)).toBe("Ship it after that.");
	});

	it("keeps the indentation of a code note after an inline comment", () => {
		const { result } = readUserMessage(MockInlineCommentWithCodeNote);

		expect(blockText(result.blocks)).toBe("    echo first\n    echo second");
	});

	it("reads an edited answer after an inline comment as an answer", () => {
		const { result, displayState } = readUserMessage(
			MockInlineCommentBeforeAnswer,
		);

		expect(result.isAsyncAnswer).toBe(true);
		expect(result.label).toBe("Comment on a quote");
		expect(result.comments).toHaveLength(1);
		expect(blockText(result.blocks)).toBe("Use the text body.");
		expect(displayState.copyText).toBe(
			"Comment fallback text.\nUse the text body.",
		);
	});

	it("reads inline comments from their text with the experiment off", () => {
		const { result } = readUserMessage(MockInlineComments, [
			"fork-family-messages",
		]);

		expect(result.label).toBeUndefined();
		expect(result.comments).toBeUndefined();
		const text = blockText(result.blocks);
		expect(countOf(text, "First fallback text.")).toBe(1);
		expect(countOf(text, "Second fallback text.")).toBe(1);
		expect(countOf(text, "Third fallback text.")).toBe(1);
	});

	it.each([
		["the experiment is off", MockPlainAnswer, ["fork-family-messages"]],
		["the version is unknown", MockUnknownVersionAnswer, undefined],
		["the block differs from the part's text", MockMismatchedAnswer, undefined],
	] as const)("reads the text once when %s", (_, message, experiments) => {
		const { result, splitAsyncAnswer, displayState } = readUserMessage(
			message,
			experiments && [...experiments],
		);

		expect(splitAsyncAnswer).toHaveBeenCalledOnce();
		expect(splitAsyncAnswer).toHaveBeenCalledWith(
			displayState.userInlineContent,
		);
		expect(result.label).toBeUndefined();
		const text = blockText(result.blocks);
		expect(countOf(text, "Use the text body.")).toBe(1);
		expect(text).not.toContain("Use the payload body.");
	});

	it("reads ordinary text before an answer as one text block", () => {
		const { result, splitAsyncAnswer } = readUserMessage(MockTextBeforeAnswer);

		expect(splitAsyncAnswer).toHaveBeenCalledOnce();
		expect(result.label).toBeUndefined();
		const text = blockText(result.blocks);
		expect(countOf(text, "A note first.")).toBe(1);
		expect(countOf(text, "Use the text body.")).toBe(1);
		expect(text).not.toContain("Use the payload body.");
	});

	it("reads two versioned parts from their text, each once", () => {
		const { result, splitAsyncAnswer } = readUserMessage(MockTwoVersionedParts);

		expect(splitAsyncAnswer).toHaveBeenCalledOnce();
		expect(result.label).toBeUndefined();
		const text = blockText(result.blocks);
		expect(countOf(text, "Use the text body.")).toBe(1);
		expect(countOf(text, "Why not prod?")).toBe(1);
		expect(text).not.toContain("Use the payload body.");
	});
});

describe("useForkFamilyMessage part origins", () => {
	it("reads a legacy answer as before", () => {
		const { result, splitAsyncAnswer } = readUserMessage(MockLegacyAnswer);

		expect(splitAsyncAnswer).toHaveBeenCalledOnce();
		expect(result.isAsyncAnswer).toBe(true);
		expect(result.label).toBeUndefined();
	});

	it.each([
		["an agent", MockAgentOriginAnswer, "From an agent"],
		["an unknown origin", MockUnknownOriginAnswer, "From an integration"],
		[
			"a user and an integration",
			MockMixedOriginAnswer,
			"From you and an integration",
		],
		[
			"an automation and its event data",
			MockAutomationWithEvent,
			"From an automation and an integration",
		],
	])("does not read text from %s as an answer", (_, message, label) => {
		const { result, splitAsyncAnswer, displayState } = readUserMessage(message);

		expect(splitAsyncAnswer).not.toHaveBeenCalled();
		expect(result.isAsyncAnswer).toBe(false);
		expect(result.familyMessage).toBeUndefined();
		expect(result.label).toBe(label);
		expect(result.blocks).toEqual(displayState.userInlineContent);
	});

	it("reads no origin label with the experiment off", () => {
		const { result, splitAsyncAnswer } = readUserMessage(
			MockAgentOriginAnswer,
			["fork-family-messages"],
		);

		expect(splitAsyncAnswer).not.toHaveBeenCalled();
		expect(result.isAsyncAnswer).toBe(false);
		expect(result.label).toBeUndefined();
	});

	it("keeps user text that looks like a family envelope as text", () => {
		const { result, displayState } = readUserMessage(MockEnvelopeLookalike);

		expect(result.familyMessage).toBeUndefined();
		expect(result.blocks).toEqual(displayState.userInlineContent);
		expect(displayState.copyText).toMatch(/^<agent-message from_chat_id=/);
	});

	it("still reads a family message that an agent sent", () => {
		const { result, displayState } = readUserMessage(MockAgentFamilyMessage);

		expect(result.familyMessage).toEqual({
			fromChatId: MockFamilyMessageSenderId,
			fromTitle: "Review the API",
			body: expect.any(String),
		});
		expect(result.isAsyncAnswer).toBe(false);
		expect(result.label).toBeUndefined();
		expect(displayState.copyText).toBe(result.familyMessage?.body);
	});

	it("reads no family message with the experiment off", () => {
		const { result } = readUserMessage(MockAgentFamilyMessage, []);

		expect(result.familyMessage).toBeUndefined();
	});

	it.each([
		["agent parts", "agent", "agent"],
		["legacy parts", undefined, undefined],
	] as const)("reads an envelope split across %s", (_, first, second) => {
		const { result, displayState } = readUserMessage(
			forkSplitEnvelope(first, second),
		);

		expect(result.familyMessage).toEqual({
			fromChatId: MockFamilyMessageSenderId,
			fromTitle: "Review the API",
			body: "Ship it.",
		});
		expect(result.label).toBeUndefined();
		expect(displayState.copyText).toBe("Ship it.");
	});

	it.each([
		["a user and an agent", "user", "agent", "From you and an agent"],
		["an agent and a user", "agent", "user", "From an agent and you"],
		[
			"an automation and an agent",
			"automation",
			"agent",
			"From an automation and an agent",
		],
		["a legacy part and an agent", undefined, "agent", "From an agent"],
		["an agent and a legacy part", "agent", undefined, "From an agent"],
	] as const)(
		"keeps an envelope split across %s as text",
		(_, first, second, label) => {
			const { result, displayState } = readUserMessage(
				forkSplitEnvelope(first, second),
			);

			expect(result.familyMessage).toBeUndefined();
			expect(result.label).toBe(label);
			expect(result.blocks).toEqual(displayState.userInlineContent);
			expect(displayState.copyText).toMatch(/^<agent-message from_chat_id=/);
			expect(countOf(blockText(result.blocks), "Ship it.")).toBe(1);
		},
	);
});
