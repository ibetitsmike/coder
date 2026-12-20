import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createRef, useState } from "react";
import { QueryClientProvider } from "react-query";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import type { ChatMessagePart, Experiment } from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import {
	MockInlineCommentPayload,
	MockInlineComments,
	MockInlineCommentWithNote,
} from "#/testHelpers/forkVersionedParts";
import { createTestQueryClient } from "#/testHelpers/renderHelpers";
import { useConversationEditingState } from "../../hooks/useConversationEditingState";
import {
	type ComposerMode,
	deriveComposerTarget,
} from "../../hooks/useQueuedMessageEdit";
import { DEFAULT_AGENT_CHAT_SEND_SHORTCUT } from "../../utils/agentChatSendShortcut";
import { buildChatInputContent } from "../../utils/chatInputContent";
import {
	draftInputStorageKeyPrefix,
	getChipNodes,
	parseStoredDraft,
} from "../../utils/draftStorage";
import { getEditableContentPayload } from "../ChatConversation/messageParsing";
import { buildPendingContent } from "../ChatConversation/pendingContent";
import { ChatMessageInput, type ChatMessageInputRef } from "./ChatMessageInput";

// Null renders without a dashboard, so the experiment list is unknown.
const withDashboard = (
	children: React.ReactNode,
	experiments: Experiment[] | null = ["fork-versioned-parts"],
	queryClient = createTestQueryClient(),
) => (
	<QueryClientProvider client={queryClient}>
		{experiments ? (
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
		) : (
			children
		)}
	</QueryClientProvider>
);

const renderInput = (
	props: Partial<React.ComponentProps<typeof ChatMessageInput>> = {},
	experiments: Experiment[] | null = ["fork-versioned-parts"],
) => {
	const inputRef = createRef<ChatMessageInputRef>();
	const onChange = vi.fn();
	render(
		withDashboard(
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
			/>,
			experiments,
		),
	);
	return { inputRef, onChange };
};

const queuedEditChatID = "chat-queued-edit";

// Wires the editing hook to the editor as the page does. The Edit button
// begins an edit of queued row 5.
const QueuedEdit: React.FC<{
	markedID: number | null;
	content: readonly ChatMessagePart[];
}> = ({ markedID, content }) => {
	const [chatInputRef] = useState(() => createRef<ChatMessageInputRef>());
	const [inputValueRef] = useState(() => ({ current: "" }));
	const [composerMode, setComposerMode] = useState<ComposerMode>("follow");
	const target = deriveComposerTarget(composerMode, markedID, true);
	const editing = useConversationEditingState({
		chatID: queuedEditChatID,
		onSend: async () => {},
		chatInputRef,
		inputValueRef,
		composerMode,
		setComposerMode,
		target,
		targetContent: target ? content : undefined,
	});
	return (
		<>
			<button
				type="button"
				onClick={() => setComposerMode({ kind: "queued", id: 5 })}
			>
				Edit
			</button>
			<ChatMessageInput
				ref={chatInputRef}
				aria-label="Chat message input"
				placeholder="Type a message..."
				initialValue={editing.editorInitialValue}
				initialEditorState={editing.initialEditorState}
				remountKey={editing.remountKey}
				onChange={editing.handleContentChange}
				onEnter={vi.fn()}
				sendShortcut={DEFAULT_AGENT_CHAT_SEND_SHORTCUT}
				disabled={false}
				hasWorkspace={false}
			/>
		</>
	);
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
	afterEach(() => {
		vi.unstubAllGlobals();
	});

	it("sends comments first, in the order they were added", async () => {
		const user = userEvent.setup();
		const { inputRef } = renderInput();
		await user.click(
			screen.getByRole("textbox", { name: "Chat message input" }),
		);
		await user.paste("Ship it after that.");

		const first = MockInlineCommentPayload;
		const repeated = {
			...MockInlineCommentPayload,
			occurrence: 2,
			comment: "And this one?",
		};
		const other = {
			...MockInlineCommentPayload,
			source_message_id: 9,
			comment: "Is that safe?",
		};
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
		act(() => inputRef.current?.addInlineComment(MockInlineCommentPayload));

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

	it("drops the answer prefix of an answer that follows a comment", async () => {
		const [comment] = MockInlineComments.content ?? [];
		const payload = getEditableContentPayload(
			[
				comment,
				{
					type: "text",
					text: "Answer to ask_user_question call call_1:\nUse staging.",
					origin: "user",
				},
			],
			{ forkInlineComments: true },
		);
		expect(payload.text).toBe(
			"Answer to ask_user_question call call_1:\nUse staging.",
		);

		const { inputRef } = renderInput({
			initialValue: payload.text,
			initialEditorState: payload.editorState,
		});
		await waitFor(() => {
			expect(inputRef.current?.getContentParts()).toEqual([
				{
					type: "inline-comment",
					comment: comment?.type === "text" ? comment.payload : undefined,
				},
				{ type: "text", text: "Use staging." },
			]);
		});
	});

	it("copies a sent comment as its fallback and pastes it back once", async () => {
		// Lexical's clipboard handlers check these jsdom-missing classes.
		vi.stubGlobal("ClipboardEvent", class ClipboardEvent extends Event {});
		vi.stubGlobal("DragEvent", class DragEvent extends MouseEvent {});
		const user = userEvent.setup();
		const [comment, note] = MockInlineCommentWithNote.content ?? [];
		const payload = getEditableContentPayload([comment, note], {
			forkInlineComments: true,
		});
		const { inputRef } = renderInput({
			initialValue: payload.text,
			initialEditorState: payload.editorState,
		});
		await user.click(
			screen.getByRole("textbox", { name: "Chat message input" }),
		);
		await user.keyboard("{Control>}a{/Control}");
		const copied = await user.copy();
		expect(copied?.getData("text/plain")).toBe(
			"Comment fallback text.\n\n\n\nShip it after that.",
		);

		act(() => inputRef.current?.clear());
		await user.paste(copied);
		await waitFor(() => {
			expect(requestContent(inputRef)).toEqual([
				{
					type: "inline-comment",
					inline_comment:
						comment?.type === "text" ? comment.payload : undefined,
				},
				{ type: "text", text: "\nShip it after that." },
			]);
		});
	});

	it("gives the pre-edit draft back when a saved queued edit with a sent comment ends", async () => {
		const user = userEvent.setup();
		const key = `${draftInputStorageKeyPrefix}${queuedEditChatID}`;
		localStorage.setItem(key, "pre-edit draft");
		const content = MockInlineCommentWithNote.content ?? [];
		const queryClient = createTestQueryClient();
		const ui = (markedID: number | null) =>
			withDashboard(
				<QueuedEdit markedID={markedID} content={content} />,
				undefined,
				queryClient,
			);

		const first = render(ui(5));
		await user.click(screen.getByRole("button", { name: "Edit" }));
		await user.click(
			screen.getByRole("textbox", { name: "Chat message input" }),
		);
		await user.paste(" edit");
		await waitFor(() => {
			expect(localStorage.getItem(`${key}.queued.5`)).not.toBeNull();
		});
		first.unmount();

		// A reload opens the marked row with its saved edit, then the row leaves.
		const second = render(ui(null));
		await act(async () => second.rerender(ui(5)));
		await waitFor(() => {
			expect(
				screen.getByRole("textbox", { name: "Chat message input" }).textContent,
			).toContain(" edit");
		});
		await act(async () => second.rerender(ui(null)));

		await waitFor(() => {
			expect(
				screen.getByRole("textbox", { name: "Chat message input" }).textContent,
			).toBe("pre-edit draft");
		});
		expect(parseStoredDraft(localStorage.getItem(key)).text).toBe(
			"pre-edit draft",
		);
		second.unmount();
		localStorage.clear();
	});

	it("cuts a new comment as its quote and comment", async () => {
		vi.stubGlobal("ClipboardEvent", class ClipboardEvent extends Event {});
		vi.stubGlobal("DragEvent", class DragEvent extends MouseEvent {});
		const user = userEvent.setup();
		const { inputRef } = renderInput();
		await user.click(
			screen.getByRole("textbox", { name: "Chat message input" }),
		);
		await user.paste("Ship it.");
		act(() => inputRef.current?.addInlineComment(MockInlineCommentPayload));
		await user.keyboard("{Control>}a{/Control}");
		const cut = await user.cut();

		expect(cut?.getData("text/plain")).toBe(
			"> Use staging.\n\nWhy not prod?\n\nShip it.",
		);
		await waitFor(() => expect(requestContent(inputRef)).toEqual([]));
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

		act(() => {
			if (draft.editorState) {
				inputRef.current?.restoreEditorState(draft.editorState);
			}
		});
		await waitFor(() => {
			expect(requestContent(inputRef)).toEqual([{ type: "text", text }]);
		});
	});

	it("keeps a saved draft's chips while the experiment list is unknown", async () => {
		const draft = getEditableContentPayload(
			MockInlineComments.content?.slice(0, 2) ?? [],
			{ forkInlineComments: true },
		);
		const { inputRef } = renderInput(
			{ initialValue: draft.text, initialEditorState: draft.editorState },
			null,
		);

		await waitFor(() => {
			expect(requestContent(inputRef)).toEqual(
				(MockInlineComments.content?.slice(0, 2) ?? []).map((part) => ({
					type: "inline-comment",
					inline_comment: part.type === "text" ? part.payload : undefined,
				})),
			);
		});
		expect(inputRef.current?.getValue()).toBe("");
	});

	it("moves a comment that is not first ahead of the other parts", () => {
		const first = MockInlineCommentPayload;
		const second = { ...MockInlineCommentPayload, occurrence: 2 };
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
		const payload = MockInlineCommentPayload;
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
