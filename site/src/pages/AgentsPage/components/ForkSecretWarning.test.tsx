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
import type { Experiment } from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockEntitlements,
} from "#/testHelpers/entities";
import fixtures from "../utils/forkSecretFixtures.json";
import { AgentChatInput, type ChatMessageInputRef } from "./AgentChatInput";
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
		expect(status).toHaveTextContent("GitHub token");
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
		expect(
			screen.queryByRole("button", { name: "Send anyway" }),
		).not.toBeInTheDocument();
		expect(screen.getByRole("textbox", { name: "Chat message" })).toHaveFocus();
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
		expect(
			screen.getByRole("button", { name: "Send anyway" }),
		).toBeInTheDocument();
	});

	it("drops a held send when the text changes", async () => {
		const user = userEvent.setup();
		const { onSend, inputRef } = renderComposer(["fork-secret-warnings"]);
		await typeMessage(user, inputRef, githubMessage);

		await user.keyboard("{Enter}");
		expect(
			screen.getByRole("button", { name: "Send anyway" }),
		).toBeInTheDocument();
		await user.click(screen.getByRole("textbox", { name: "Chat message" }));
		await user.keyboard(" again");

		await waitFor(() =>
			expect(
				screen.queryByRole("button", { name: "Send anyway" }),
			).not.toBeInTheDocument(),
		);
		expect(screen.getByRole("status")).toHaveTextContent("GitHub token");
		await user.keyboard("{Enter}");
		expect(onSend).not.toHaveBeenCalled();
	});

	it("sends benign IDs and hashes without a warning", async () => {
		const user = userEvent.setup();
		const { onSend, inputRef } = renderComposer(["fork-secret-warnings"]);
		const text =
			"Fixed in 3f2a9c1e7b4d5a6f8e9d0c1b2a3f4e5d6c7b8a9f, request 0b7c1e2a-4f3d-4a5b-a6c7-d8e9f0a1b2c3";
		await typeMessage(user, inputRef, text);

		await user.keyboard("{Enter}");
		expect(onSend).toHaveBeenCalledWith(text, undefined);
		expect(screen.queryByRole("status")).not.toBeInTheDocument();
	});

	it("sends right away with the experiment off", async () => {
		const user = userEvent.setup();
		const { onSend, inputRef } = renderComposer([]);
		await typeMessage(user, inputRef, githubMessage);

		await user.keyboard("{Enter}");
		expect(onSend).toHaveBeenCalledTimes(1);
		expect(screen.queryByRole("status")).not.toBeInTheDocument();
	});

	it("pastes long text inline when it looks like a credential", async () => {
		const onAttach = vi.fn();
		const { inputRef } = renderComposer(["fork-secret-warnings"], {
			onAttach,
			attachments: [],
		});
		const text = largePaste(githubMessage);
		pasteText(text);

		await waitFor(() => expect(inputRef.current?.getValue()).toBe(text));
		expect(onAttach).not.toHaveBeenCalled();
		expect(await screen.findByRole("status")).toHaveTextContent("GitHub token");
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
		const highlights = new Map<string, { ranges: Range[] }>();
		vi.stubGlobal("CSS", { highlights });
		vi.stubGlobal(
			"Highlight",
			class {
				ranges: Range[];
				constructor(...ranges: Range[]) {
					this.ranges = ranges;
				}
			},
		);
		const user = userEvent.setup();
		const { inputRef } = renderComposer(["fork-secret-warnings"]);
		await typeMessage(user, inputRef, githubMessage);

		await waitFor(() =>
			expect(
				highlights
					.get(forkSecretHighlightName)
					?.ranges.map((range) => range.toString()),
			).toEqual([githubValue]),
		);

		act(() => inputRef.current?.clear());
		await waitFor(() =>
			expect(highlights.has(forkSecretHighlightName)).toBe(false),
		);
	});
});
