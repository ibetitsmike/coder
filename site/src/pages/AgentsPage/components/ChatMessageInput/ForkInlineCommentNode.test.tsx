import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createRef } from "react";
import { QueryClientProvider } from "react-query";
import { beforeAll, describe, expect, it, vi } from "vitest";
import type {
	ChatInlineCommentPayload,
	Experiment,
} from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import {
	MockInlineComments,
	MockInlineCommentWithNote,
} from "#/testHelpers/forkVersionedParts";
import { createTestQueryClient } from "#/testHelpers/renderHelpers";
import { DEFAULT_AGENT_CHAT_SEND_SHORTCUT } from "../../utils/agentChatSendShortcut";
import { buildChatInputContent } from "../../utils/chatInputContent";
import { getChipNodes } from "../../utils/draftStorage";
import { getEditableContentPayload } from "../ChatConversation/messageParsing";
import { buildPendingContent } from "../ChatConversation/pendingContent";
import { ChatMessageInput, type ChatMessageInputRef } from "./ChatMessageInput";

const comment = (
	overrides: Partial<ChatInlineCommentPayload> = {},
): ChatInlineCommentPayload => ({
	source_message_id: 7,
	source_part_index: 0,
	occurrence: 1,
	quote: "Use staging.",
	comment: "Why not prod?",
	...overrides,
});

const renderInput = (
	props: Partial<React.ComponentProps<typeof ChatMessageInput>> = {},
	experiments: Experiment[] = ["fork-versioned-parts"],
) => {
	const inputRef = createRef<ChatMessageInputRef>();
	const onChange = vi.fn();
	render(
		<QueryClientProvider client={createTestQueryClient()}>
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
				<ChatMessageInput
					placeholder="Type a message..."
					initialValue=""
					onEnter={vi.fn()}
					sendShortcut={DEFAULT_AGENT_CHAT_SEND_SHORTCUT}
					disabled={false}
					hasWorkspace={false}
					aria-label="Chat message input"
					{...props}
					onChange={onChange}
					ref={inputRef}
				/>
			</DashboardContext.Provider>
		</QueryClientProvider>,
	);
	return { inputRef, onChange };
};

const requestContent = (
	inputRef: React.RefObject<ChatMessageInputRef | null>,
) =>
	buildChatInputContent({
		message: inputRef.current?.getValue() ?? "",
		composerParts: inputRef.current?.getContentParts() ?? [],
	}).content;

beforeAll(() => {
	Object.defineProperty(Range.prototype, "getBoundingClientRect", {
		configurable: true,
		value: () => new DOMRect(0, 0, 1, 16),
	});
});

describe("ForkInlineCommentNode", () => {
	it("sends comments first, in the order they were added", async () => {
		const user = userEvent.setup();
		const { inputRef } = renderInput();
		await user.click(
			screen.getByRole("textbox", { name: "Chat message input" }),
		);
		await user.paste("Ship it after that.");

		const first = comment();
		const repeated = comment({ occurrence: 2, comment: "And this one?" });
		const other = comment({ source_message_id: 9, comment: "Is that safe?" });
		act(() => {
			inputRef.current?.addInlineComment(first);
			inputRef.current?.addInlineComment(repeated);
			inputRef.current?.addInlineComment(other);
		});

		await waitFor(() => {
			expect(requestContent(inputRef)).toEqual([
				{ type: "inline-comment", inline_comment: first },
				{ type: "inline-comment", inline_comment: repeated },
				{ type: "inline-comment", inline_comment: other },
				{ type: "text", text: "Ship it after that." },
			]);
		});
		expect(inputRef.current?.getValue()).toBe("Ship it after that.");
	});

	it("counts a lone comment as content and removes it with its button", async () => {
		const user = userEvent.setup();
		const { inputRef, onChange } = renderInput();
		await waitFor(() => expect(inputRef.current).not.toBeNull());
		act(() => inputRef.current?.addInlineComment(comment()));

		await waitFor(() => {
			expect(onChange).toHaveBeenLastCalledWith("", expect.any(String), true);
		});
		await user.click(screen.getByRole("button", { name: "Remove comment" }));

		await waitFor(() => {
			expect(onChange).toHaveBeenLastCalledWith("", expect.any(String), false);
		});
		expect(requestContent(inputRef)).toEqual([]);
	});

	it("restores sent comments as chips when the experiment is on", async () => {
		const content = [
			...(MockInlineComments.content ?? []),
			...(MockInlineCommentWithNote.content?.slice(1) ?? []),
		];
		const payload = getEditableContentPayload(content, {
			forkInlineComments: true,
		});
		expect(payload.text).toBe("\nShip it after that.");
		expect(getChipNodes(payload.editorState)).toHaveLength(3);

		const { inputRef } = renderInput({
			initialValue: payload.text,
			initialEditorState: payload.editorState,
		});
		await waitFor(() => {
			expect(inputRef.current?.getContentParts()).toEqual([
				...(MockInlineComments.content ?? []).map((part) => ({
					type: "inline-comment",
					comment: part.type === "text" ? part.payload : undefined,
				})),
				{ type: "text", text: "\nShip it after that." },
			]);
		});
	});

	it("edits the fallback text when the experiment is off", () => {
		const content = MockInlineComments.content ?? [];
		expect(getEditableContentPayload(content)).toEqual({
			text: "First fallback text.\nSecond fallback text.\nThird fallback text.\n",
			fileBlocks: undefined,
			editorState: undefined,
		});
	});

	it("turns a saved draft's chips into text when the experiment is off", async () => {
		const draft = getEditableContentPayload(
			[
				...(MockInlineComments.content?.slice(0, 2) ?? []),
				...(MockInlineCommentWithNote.content?.slice(1) ?? []),
			],
			{ forkInlineComments: true },
		);
		const text =
			"> Use staging.\n\nWhy not prod?\n\n> Use staging.\n\nAnd this one?\n\n\nShip it after that.";
		const { inputRef } = renderInput(
			{ initialValue: draft.text, initialEditorState: draft.editorState },
			[],
		);

		await waitFor(() => {
			expect(requestContent(inputRef)).toEqual([{ type: "text", text }]);
		});
		expect(inputRef.current?.getValue()).toBe(text);
		expect(
			screen.queryByRole("button", { name: "Remove comment" }),
		).not.toBeInTheDocument();

		act(() => {
			if (draft.editorState) {
				inputRef.current?.restoreEditorState(draft.editorState);
			}
		});
		await waitFor(() => {
			expect(requestContent(inputRef)).toEqual([{ type: "text", text }]);
		});
	});

	it("moves a comment that is not first ahead of the other parts", () => {
		const first = comment();
		const second = comment({ occurrence: 2 });
		expect(
			buildChatInputContent({
				message: "Note",
				composerParts: [
					{ type: "text", text: "Note" },
					{ type: "inline-comment", comment: first },
					{ type: "skill-invocation", source: "project", name: "triage" },
					{ type: "inline-comment", comment: second },
				],
			}).content,
		).toEqual([
			{ type: "inline-comment", inline_comment: first },
			{ type: "inline-comment", inline_comment: second },
			{ type: "text", text: "Note" },
			{
				type: "skill-invocation",
				skill_source: "project",
				skill_name: "triage",
			},
		]);
	});

	it("shows a pending comment as the part the server stores", () => {
		const payload = comment();
		expect(
			buildPendingContent({
				requestContent: [{ type: "inline-comment", inline_comment: payload }],
			}),
		).toEqual([
			{
				type: "text",
				text: "Why not prod?",
				kind: "inline-comment",
				kind_version: 1,
				payload,
			},
		]);
	});
});
