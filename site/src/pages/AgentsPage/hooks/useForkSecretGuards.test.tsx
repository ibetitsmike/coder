import { act, renderHook } from "@testing-library/react";
import type React from "react";
import { createRef, useState } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { Experiment } from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockEntitlements,
} from "#/testHelpers/entities";
import type { ChatMessageInputRef } from "../components/AgentChatInput";
import {
	emptyInputStorageKey,
	useEmptyStateDraft,
} from "../components/AgentCreateForm";
import type { EditingTarget } from "../components/ChatConversation/types";
import { draftInputStorageKeyPrefix } from "../utils/draftStorage";
import fixtures from "../utils/forkSecretFixtures.json";
import { useConversationEditingState } from "./useConversationEditingState";
import {
	type ComposerMode,
	deriveComposerTarget,
} from "./useQueuedMessageEdit";

// Synthetic values from the fixtures, joined at run time so the source holds
// no whole credential.
const secretMessages = fixtures.secrets.map((secret) => secret.parts.join(""));
const secretMessage = secretMessages[0];

const dashboard =
	(experiments: Experiment[]) =>
	({ children }: React.PropsWithChildren) => (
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
			{children}
		</DashboardContext.Provider>
	);

const on: Experiment[] = ["fork-secret-warnings"];

beforeEach(() => {
	localStorage.clear();
});

describe("useEmptyStateDraft with fork-secret-warnings", () => {
	it("keeps the last draft when the text looks like a credential", () => {
		const { result } = renderHook(() => useEmptyStateDraft(), {
			wrapper: dashboard(on),
		});
		act(() => result.current.handleContentChange("deploy", "deploy", false));
		for (const message of secretMessages) {
			act(() => result.current.handleContentChange(message, message, false));
			expect(localStorage.getItem(emptyInputStorageKey)).toBe("deploy");
		}
		// The composer still holds the text, so Edit can change it.
		expect(result.current.getCurrentContent()).toBe(secretMessages.at(-1));
	});

	it("stores the draft with the experiment off", () => {
		const { result } = renderHook(() => useEmptyStateDraft(), {
			wrapper: dashboard([]),
		});
		act(() =>
			result.current.handleContentChange(secretMessage, secretMessage, false),
		);
		expect(localStorage.getItem(emptyInputStorageKey)).toBe(secretMessage);
	});
});

describe("useConversationEditingState with fork-secret-warnings", () => {
	const chatID = "chat-605";
	const draftKey = `${draftInputStorageKeyPrefix}${chatID}`;

	const renderEditing = (experiments: Experiment[]) => {
		const content = new Map<number, string>();
		const chatInputRef = createRef<ChatMessageInputRef>();
		const inputValueRef = { current: "" };
		const hook = renderHook(
			({ markedID }: { markedID: number | null }) => {
				const [composerMode, setComposerMode] =
					useState<ComposerMode>("follow");
				const target = deriveComposerTarget(composerMode, markedID, true);
				const editing = useConversationEditingState({
					chatID,
					onSend: vi.fn().mockResolvedValue(undefined),
					chatInputRef,
					inputValueRef,
					composerMode,
					setComposerMode,
					target,
					targetContent:
						target?.kind === "queued" && content.has(target.id)
							? [{ type: "text", text: content.get(target.id) ?? "" }]
							: undefined,
					onLoadedTargetChange: vi.fn(),
				});
				return { ...editing, setComposerMode };
			},
			{
				initialProps: { markedID: null as number | null },
				wrapper: dashboard(experiments),
			},
		);
		const beginQueuedEdit = (target: EditingTarget, text: string) => {
			content.set(target.id, text);
			hook.rerender({ markedID: target.id });
			hook.result.current.setComposerMode(target);
		};
		return { ...hook, beginQueuedEdit };
	};

	it("keeps the last chat draft when the text looks like a credential", () => {
		const { result } = renderEditing(on);
		act(() => result.current.handleContentChange("deploy", "deploy", false));
		act(() =>
			result.current.handleContentChange(secretMessage, secretMessage, false),
		);
		expect(localStorage.getItem(draftKey)).toBe("deploy");

		// Editing the value out stores the draft again.
		act(() =>
			result.current.handleContentChange(
				"deploy with the token",
				"deploy with the token",
				false,
			),
		);
		expect(localStorage.getItem(draftKey)).toBe("deploy with the token");
	});

	it("keeps the last queued edit when the text looks like a credential", () => {
		const { result, beginQueuedEdit } = renderEditing(on);
		const queuedKey = `${draftKey}.queued.7`;
		act(() => beginQueuedEdit({ kind: "queued", id: 7 }, "queued text"));
		act(() =>
			result.current.handleContentChange("queued edit", "queued edit", false),
		);
		const saved = localStorage.getItem(queuedKey);
		expect(saved).toContain("queued edit");

		act(() =>
			result.current.handleContentChange(secretMessage, secretMessage, false),
		);
		expect(localStorage.getItem(queuedKey)).toBe(saved);
	});

	it("restores the unstored draft when an edit is canceled", () => {
		const { result, beginQueuedEdit } = renderEditing(on);
		const stateOf = (text: string) =>
			JSON.stringify({
				root: {
					type: "root",
					children: [{ type: "paragraph", children: [{ type: "text", text }] }],
				},
			});
		act(() =>
			result.current.handleContentChange("deploy", stateOf("deploy"), false),
		);
		act(() =>
			result.current.handleContentChange(
				secretMessage,
				stateOf(secretMessage),
				false,
			),
		);
		act(() => beginQueuedEdit({ kind: "queued", id: 7 }, "queued text"));
		act(() => result.current.handleCancelEdit());

		expect(result.current.editorInitialValue).toBe(secretMessage);
		expect(result.current.initialEditorState).toBe(stateOf(secretMessage));
		expect(localStorage.getItem(draftKey)).toBe(stateOf("deploy"));
	});

	it("stores the chat draft with the experiment off", () => {
		const { result } = renderEditing([]);
		act(() =>
			result.current.handleContentChange(secretMessage, secretMessage, false),
		);
		expect(localStorage.getItem(draftKey)).toBe(secretMessage);
	});
});
