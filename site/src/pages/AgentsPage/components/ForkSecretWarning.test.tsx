import {
	act,
	fireEvent,
	render,
	screen,
	waitFor,
} from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createRef } from "react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { AppProviders } from "#/AppProviders";
import type { ChatMessagePart, Experiment } from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockEntitlements,
} from "#/testHelpers/entities";
import {
	MockInlineCommentPayload,
	MockInlineCommentWithNote,
} from "#/testHelpers/forkVersionedParts";
import fixtures from "../utils/forkSecretFixtures.json";
import { AgentChatInput, type ChatMessageInputRef } from "./AgentChatInput";
import { getEditableContentPayload } from "./ChatConversation/messageParsing";
import { forkSecretHighlightName } from "./ChatMessageInput/ForkSecretHighlightPlugin";

// Synthetic values from the fixtures, joined at run time so the source holds
// no whole credential.
const fixture = (name: string) => {
	const found = fixtures.secrets.find((secret) => secret.name === name);
	if (!found) {
		throw new Error(`missing fixture ${name}`);
	}
	return found.parts.join("");
};
const githubMessage = fixture("GitHub classic token");
const githubValue = githubMessage.match(/gh[a-z]_\w+/)?.[0] ?? "";

const renderComposer = (
	experiments: Experiment[],
	props: Partial<React.ComponentProps<typeof AgentChatInput>> = {},
) => {
	const onSend = vi.fn();
	const inputRef = createRef<ChatMessageInputRef>();
	render(
		<AppProviders>
			<DashboardContext.Provider
				value={{
					entitlements: MockEntitlements,
					experiments,
					appearance: MockAppearanceConfig,
					buildInfo: MockBuildInfo,
					organizations: [],
					showOrganizations: false,
					canViewOrganizationSettings: false,
				}}
			>
				<AgentChatInput
					onSend={onSend}
					inputRef={inputRef}
					isDisabled={false}
					isLoading={false}
					selectedModel="model-config-1"
					onModelChange={vi.fn()}
					modelOptions={[
						{
							id: "model-config-1",
							provider: "openai",
							model: "gpt-4o",
							displayName: "GPT-4o",
						},
					]}
					modelSelectorPlaceholder="Select model"
					hasModelOptions
					canConfigureAgentSetup={false}
					initialValue=""
					onContentChange={vi.fn()}
					planModeEnabled={false}
					onPlanModeToggle={vi.fn()}
					isModelCatalogLoading={false}
					{...props}
				/>
			</DashboardContext.Provider>
		</AppProviders>,
		{ wrapper: MemoryRouter },
	);
	return { onSend, inputRef };
};

const typeMessage = async (
	user: ReturnType<typeof userEvent.setup>,
	inputRef: React.RefObject<ChatMessageInputRef | null>,
	text: string,
) => {
	await user.click(screen.getByRole("textbox", { name: "Chat message" }));
	await user.paste(text);
	await waitFor(() => expect(inputRef.current?.getValue()).toBe(text));
};

const pasteText = (text: string) =>
	fireEvent.paste(screen.getByRole("textbox", { name: "Chat message" }), {
		clipboardData: {
			files: [],
			types: ["text/plain"],
			getData: (type: string) => (type === "text/plain" ? text : ""),
		},
	});

// A pasted log long enough to become a file attachment.
const largePaste = (line: string) =>
	[...Array.from({ length: 12 }, (_, i) => `step ${i} ok`), line].join("\n");

afterEach(() => {
	vi.unstubAllGlobals();
});

beforeAll(() => {
	Object.defineProperty(Range.prototype, "getBoundingClientRect", {
		configurable: true,
		value: () => new DOMRect(0, 0, 1, 16),
	});
});

describe("fork-secret-warnings composer", () => {
	it("names the kind of credential without its value", async () => {
		const user = userEvent.setup();
		const { inputRef } = renderComposer(["fork-secret-warnings"]);
		await typeMessage(user, inputRef, githubMessage);

		const status = await screen.findByRole("status");
		expect(status.textContent).toContain("GitHub token");
		expect(status.textContent).not.toContain(githubValue);
		expect(status.textContent).not.toContain(githubValue.slice(4, 12));
	});

	it("holds a send, and Edit keeps the draft without sending", async () => {
		const user = userEvent.setup();
		const { onSend, inputRef } = renderComposer(["fork-secret-warnings"]);
		await typeMessage(user, inputRef, githubMessage);

		await user.keyboard("{Enter}");
		expect(onSend).not.toHaveBeenCalled();
		await user.click(screen.getByRole("button", { name: "Edit" }));

		expect(onSend).not.toHaveBeenCalled();
		expect(inputRef.current?.getValue()).toBe(githubMessage);
		expect(screen.getByRole("textbox", { name: "Chat message" })).toHaveFocus();

		await user.keyboard("{Enter}");
		expect(onSend).not.toHaveBeenCalled();
	});

	it("sends the reviewed text once with Send anyway", async () => {
		const user = userEvent.setup();
		const { onSend, inputRef } = renderComposer(["fork-secret-warnings"]);
		await typeMessage(user, inputRef, githubMessage);

		await user.keyboard("{Enter}");
		await user.click(screen.getByRole("button", { name: "Send anyway" }));
		expect(onSend).toHaveBeenCalledTimes(1);
		expect(onSend).toHaveBeenCalledWith(githubMessage, undefined);

		// The override covered that one send: the same text asks again.
		await user.click(screen.getByRole("textbox", { name: "Chat message" }));
		await user.keyboard("{Enter}");
		expect(onSend).toHaveBeenCalledTimes(1);
		await user.click(screen.getByRole("button", { name: "Send anyway" }));
		expect(onSend).toHaveBeenCalledTimes(2);
	});

	it("drops a held send when the text changes", async () => {
		const user = userEvent.setup();
		const { onSend, inputRef } = renderComposer(["fork-secret-warnings"]);
		await typeMessage(user, inputRef, githubMessage);

		await user.keyboard("{Enter}");
		await user.click(screen.getByRole("textbox", { name: "Chat message" }));
		await user.keyboard(" again");
		const changed = `${githubMessage} again`;
		await waitFor(() => expect(inputRef.current?.getValue()).toBe(changed));

		await user.keyboard("{Enter}");
		expect(onSend).not.toHaveBeenCalled();
		await user.click(screen.getByRole("button", { name: "Send anyway" }));
		expect(onSend).toHaveBeenCalledTimes(1);
		expect(onSend).toHaveBeenCalledWith(changed, undefined);
	});

	it("sends benign IDs and hashes without a warning", async () => {
		const user = userEvent.setup();
		const { onSend, inputRef } = renderComposer(["fork-secret-warnings"]);
		const text =
			"Fixed in 3f2a9c1e7b4d5a6f8e9d0c1b2a3f4e5d6c7b8a9f, request 0b7c1e2a-4f3d-4a5b-a6c7-d8e9f0a1b2c3";
		await typeMessage(user, inputRef, text);

		await user.keyboard("{Enter}");
		expect(onSend).toHaveBeenCalledWith(text, undefined);
	});

	it("sends right away with the experiment off", async () => {
		const user = userEvent.setup();
		const { onSend, inputRef } = renderComposer([]);
		await typeMessage(user, inputRef, githubMessage);

		await user.keyboard("{Enter}");
		expect(onSend).toHaveBeenCalledTimes(1);
	});

	it("pastes long text inline when it looks like a credential", async () => {
		const user = userEvent.setup();
		const onAttach = vi.fn();
		const { onSend, inputRef } = renderComposer(["fork-secret-warnings"], {
			onAttach,
			attachments: [],
		});
		const text = largePaste(githubMessage);
		pasteText(text);

		await waitFor(() => expect(inputRef.current?.getValue()).toBe(text));
		expect(onAttach).not.toHaveBeenCalled();
		await user.click(screen.getByRole("textbox", { name: "Chat message" }));
		await user.keyboard("{Enter}");
		expect(onSend).not.toHaveBeenCalled();
	});

	it("still turns long benign text into an attachment", async () => {
		const onAttach = vi.fn();
		renderComposer(["fork-secret-warnings"], { onAttach, attachments: [] });
		pasteText(largePaste("commit 3f2a9c1e7b4d5a6f8e9d0c1b2a3f4e5d6c7b8a9f"));

		await waitFor(() => expect(onAttach).toHaveBeenCalledTimes(1));
	});

	it("turns long text into an attachment with the experiment off", async () => {
		const onAttach = vi.fn();
		renderComposer([], { onAttach, attachments: [] });
		pasteText(largePaste(githubMessage));

		await waitFor(() => expect(onAttach).toHaveBeenCalledTimes(1));
	});

	it("highlights exactly the value in the editor", async () => {
		const highlights = new Map<string, Set<Range>>();
		vi.stubGlobal("CSS", { highlights });
		// Highlight is set-like in the browser.
		vi.stubGlobal("Highlight", class extends Set<Range> {});
		const user = userEvent.setup();
		const { inputRef } = renderComposer(["fork-secret-warnings"]);
		await typeMessage(user, inputRef, githubMessage);

		await waitFor(() => {
			const highlight = highlights.get(forkSecretHighlightName);
			expect(
				highlight && [...highlight].map((range) => range.toString()),
			).toEqual([githubValue]);
		});

		act(() => inputRef.current?.clear());
		await waitFor(() =>
			expect(highlights.has(forkSecretHighlightName)).toBe(false),
		);
	});
});

describe("fork-secret-warnings with inline comments", () => {
	const on: Experiment[] = ["fork-secret-warnings", "fork-versioned-parts"];
	const secretComment = { ...MockInlineCommentPayload, comment: githubMessage };
	const addComment = async (
		inputRef: React.RefObject<ChatMessageInputRef | null>,
		comment = secretComment,
	) => {
		const before = inputRef.current?.getContentParts().length ?? 0;
		act(() => inputRef.current?.addInlineComment(comment));
		await waitFor(() =>
			expect(inputRef.current?.getContentParts()).toHaveLength(before + 1),
		);
	};

	it("warns about a note without its value and holds the send", async () => {
		const user = userEvent.setup();
		const { onSend, inputRef } = renderComposer(on);
		await typeMessage(user, inputRef, "Ship it.");
		await addComment(inputRef);

		const status = await screen.findByRole("status");
		expect(status.textContent).toContain("GitHub token");
		expect(status.textContent).toContain("in an inline comment");
		expect(status.textContent).not.toContain(githubValue);
		expect(status.textContent).not.toContain(githubValue.slice(4, 12));

		await user.click(screen.getByRole("textbox", { name: "Chat message" }));
		await user.keyboard("{Enter}");
		expect(onSend).not.toHaveBeenCalled();
		await user.click(screen.getByRole("button", { name: "Edit" }));
		expect(onSend).not.toHaveBeenCalled();
		expect(inputRef.current?.getContentParts()).toEqual([
			{ type: "inline-comment", comment: secretComment },
			{ type: "text", text: "Ship it." },
		]);
	});

	it("sends once with Send anyway, in order and without a copy", async () => {
		const user = userEvent.setup();
		const { onSend, inputRef } = renderComposer(on);
		await typeMessage(user, inputRef, "Ship it.");
		await addComment(inputRef);

		await user.keyboard("{Enter}");
		await user.click(screen.getByRole("button", { name: "Send anyway" }));
		expect(onSend).toHaveBeenCalledTimes(1);
		expect(onSend).toHaveBeenCalledWith("Ship it.", undefined);
		expect(inputRef.current?.getContentParts()).toEqual([
			{ type: "inline-comment", comment: secretComment },
			{ type: "text", text: "Ship it." },
		]);

		await user.click(screen.getByRole("textbox", { name: "Chat message" }));
		await user.keyboard("{Enter}");
		expect(onSend).toHaveBeenCalledTimes(1);
	});

	it("drops a held send when the comment is removed", async () => {
		const user = userEvent.setup();
		const { onSend, inputRef } = renderComposer(on);
		await typeMessage(user, inputRef, "Ship it.");
		await addComment(inputRef);
		await user.keyboard("{Enter}");
		expect(screen.getByRole("button", { name: "Send anyway" })).toBeVisible();

		await user.click(screen.getByRole("button", { name: "Remove comment" }));
		await waitFor(() =>
			expect(
				screen.queryByRole("button", { name: "Send anyway" }),
			).not.toBeInTheDocument(),
		);
		await user.click(screen.getByRole("textbox", { name: "Chat message" }));
		await user.keyboard("{Enter}");
		expect(onSend).toHaveBeenCalledTimes(1);
		expect(onSend).toHaveBeenCalledWith("Ship it.", undefined);
	});

	it("drops a held send of a text value when a comment is added", async () => {
		const user = userEvent.setup();
		const { onSend, inputRef } = renderComposer(on);
		await typeMessage(user, inputRef, githubMessage);
		await user.keyboard("{Enter}");
		expect(screen.getByRole("button", { name: "Send anyway" })).toBeVisible();

		await addComment(inputRef, MockInlineCommentPayload);
		await waitFor(() =>
			expect(
				screen.queryByRole("button", { name: "Send anyway" }),
			).not.toBeInTheDocument(),
		);
		await user.click(screen.getByRole("textbox", { name: "Chat message" }));
		await user.keyboard("{Enter}");
		expect(onSend).not.toHaveBeenCalled();
		await user.click(screen.getByRole("button", { name: "Send anyway" }));
		expect(onSend).toHaveBeenCalledTimes(1);
	});

	it("holds a restored draft whose comment holds a value", async () => {
		const user = userEvent.setup();
		const [commentPart, notePart] = MockInlineCommentWithNote.content ?? [];
		if (commentPart?.type !== "text" || !notePart) {
			throw new Error("the mock holds no inline comment and note");
		}
		const secretPart: ChatMessagePart = {
			...commentPart,
			payload: secretComment,
		};
		const payload = getEditableContentPayload([secretPart, notePart], {
			forkInlineComments: true,
		});
		const { onSend, inputRef } = renderComposer(on, {
			initialValue: payload.text,
			initialEditorState: payload.editorState,
		});
		await waitFor(() =>
			expect(inputRef.current?.getContentParts()[0]).toEqual({
				type: "inline-comment",
				comment: secretComment,
			}),
		);

		await user.click(screen.getByRole("textbox", { name: "Chat message" }));
		await user.keyboard("{Enter}");
		expect(onSend).not.toHaveBeenCalled();
		expect(screen.getByRole("button", { name: "Send anyway" })).toBeVisible();
	});

	it("sends a benign comment right away", async () => {
		const user = userEvent.setup();
		const { onSend, inputRef } = renderComposer(on);
		await typeMessage(user, inputRef, "Ship it.");
		await addComment(inputRef, MockInlineCommentPayload);

		await user.click(screen.getByRole("textbox", { name: "Chat message" }));
		await user.keyboard("{Enter}");
		expect(onSend).toHaveBeenCalledTimes(1);
		expect(screen.queryByRole("status")).not.toBeInTheDocument();
	});
});
