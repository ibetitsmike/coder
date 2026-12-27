import { describe, expect, it } from "vitest";
import type { Chat } from "#/api/typesGenerated";
import { MockChat } from "#/testHelpers/chatEntities";
import type { LiveStatusModel } from "../components/ChatConversation/liveStatusModel";
import {
	getSafetyPause,
	getSafetyPauseContinuer,
	getSafetyPausedChats,
	hasWaitingSteerMessages,
} from "./forkSafetyPause";

const mockPausedChat: Chat = {
	...MockChat,
	status: "error",
	last_error: {
		message: "Paused: a loop.",
		kind: "safety_pause",
		retryable: false,
	},
};

const mockFailedSend: LiveStatusModel = {
	phase: "failed",
	hasAccumulatedOutput: false,
	title: "Request failed",
	kind: "generic",
	message: "The send failed.",
};

describe("getSafetyPause", () => {
	const { last_error: lastError } = mockPausedChat;

	it("uses the pause of the stream before the chat record has it", () => {
		const status: LiveStatusModel = {
			...mockFailedSend,
			kind: "safety_pause",
			message: "Paused: from the stream.",
		};
		expect(getSafetyPause(status, "error", undefined)?.message).toBe(
			"Paused: from the stream.",
		);
	});

	it("keeps the pause next to the error of a failed send", () => {
		expect(getSafetyPause(mockFailedSend, "error", lastError)).toBe(lastError);
	});

	it.each([
		{ name: "another error", chatStatus: "error", error: undefined },
		{ name: "a chat that runs again", chatStatus: "running", error: lastError },
	] as const)("has no pause for $name", ({ chatStatus, error }) => {
		expect(getSafetyPause(mockFailedSend, chatStatus, error)).toBeUndefined();
	});

	it("has no pause while a message starts the next turn", () => {
		expect(
			getSafetyPause(
				{ phase: "starting", hasAccumulatedOutput: false },
				"error",
				lastError,
			),
		).toBeUndefined();
	});
});

it.each([
	{ chat: {}, isReadOnly: false, continuer: "viewer" },
	{ chat: {}, isReadOnly: true, continuer: "owner" },
	{ chat: { archived: true }, isReadOnly: true, continuer: "nobody" },
	{ chat: { parent_chat_id: "a" }, isReadOnly: false, continuer: "viewer" },
	{
		chat: { parent_chat_id: "a", labels: { coder_workflow_run: "run" } },
		isReadOnly: false,
		continuer: "nobody",
	},
	// A user can set any label on a root chat.
	{
		chat: { labels: { coder_workflow_run: "run" } },
		isReadOnly: false,
		continuer: "viewer",
	},
] as const)("lets the $continuer continue $chat", (test) => {
	expect(getSafetyPauseContinuer(test.chat, test.isReadOnly)).toBe(
		test.continuer,
	);
});

it("tells the messages before the next model call from those after the turn", () => {
	expect(hasWaitingSteerMessages([{ busy_behavior: "queue" }])).toBe(false);
	expect(
		hasWaitingSteerMessages([
			{ busy_behavior: "queue" },
			{ busy_behavior: "steer" },
		]),
	).toBe(true);
});

it("counts the paused chats of a family that somebody can continue", () => {
	const chats: Chat[] = [
		{ ...mockPausedChat, id: "child" },
		{ ...mockPausedChat, id: "nested", parent_chat_id: "child" },
		{ ...mockPausedChat, id: "archived", archived: true },
		{
			...mockPausedChat,
			id: "step",
			parent_chat_id: "child",
			labels: { coder_workflow_run: "run" },
		},
		{ ...mockPausedChat, id: "continued", status: "running" },
		{
			...mockPausedChat,
			id: "failed",
			last_error: {
				message: "Overloaded",
				kind: "overloaded",
				retryable: false,
			},
		},
		{ ...MockChat, id: "idle" },
	];
	expect(getSafetyPausedChats(chats).map((chat) => chat.id)).toEqual([
		"child",
		"nested",
	]);
});
