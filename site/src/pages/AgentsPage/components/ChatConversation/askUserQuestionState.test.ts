import { describe, expect, it } from "vitest";
import type { ChatMessage, ChatQueuedMessage } from "#/api/typesGenerated";
import {
	MockChatMessage,
	MockChatQueuedMessage,
} from "#/testHelpers/chatEntities";
import {
	MockBashMessages,
	mockNestedCall,
} from "#/testHelpers/forkNestedCalls";
import { MockInlineComments } from "#/testHelpers/forkVersionedParts";
import { deriveAskUserQuestionState } from "./askUserQuestionState";
import { forkAttachNestedTools, getNestedToolsByCall } from "./forkNestedTools";
import { parseMessagesWithMergedTools } from "./messageParsing";
import { MockAsyncQuestionResult, workingStepMessages } from "./storyFixtures";
import type { MergedTool } from "./types";

let nextMessageId = 1;

const userMessage = (text: string): ChatMessage => ({
	...MockChatMessage,
	id: nextMessageId++,
	role: "user",
	content: [{ type: "text", text }],
});

const questionCall = (toolCallId: string, startedAt?: string): ChatMessage => ({
	...MockChatMessage,
	id: nextMessageId++,
	role: "assistant",
	content: [
		{
			type: "tool-call",
			tool_call_id: toolCallId,
			tool_name: "ask_user_question",
			args: {},
			created_at: startedAt,
		},
	],
});

const questionStep = (
	toolCallId: string,
	options: { async?: boolean; isError?: boolean; startedAt?: string } = {},
): ChatMessage[] => [
	questionCall(toolCallId, options.startedAt),
	{
		...MockChatMessage,
		id: nextMessageId++,
		role: "tool",
		content: [
			{
				type: "tool-result",
				tool_call_id: toolCallId,
				tool_name: "ask_user_question",
				is_error: options.isError,
				result: options.isError
					? "questions[0].options must contain 2-4 items"
					: {
							output: JSON.stringify({
								questions: MockAsyncQuestionResult.questions,
								async: options.async,
							}),
						},
			},
		],
	},
];

const boundaryStep = (
	toolName: "chat_cleared" | "chat_summarized",
): ChatMessage[] => {
	const id = nextMessageId;
	nextMessageId += 2;
	return workingStepMessages({
		id,
		toolCallId: `boundary-${id}`,
		callAt: 1,
		resultAt: 1,
		toolName,
	});
};

const answerMessage = (toolCallId: string) =>
	`Answer to ask_user_question call ${toolCallId}:\nBackend`;

const queued = (text: string, createdAt?: string): ChatQueuedMessage => ({
	...MockChatQueuedMessage,
	content: [{ type: "text", text }],
	created_at: createdAt ?? MockChatQueuedMessage.created_at,
});

const derive = (
	messages: ChatMessage[],
	{
		liveTools = [],
		queuedMessages = [],
		pendingToolCallIDs,
	}: {
		liveTools?: MergedTool[];
		queuedMessages?: ChatQueuedMessage[];
		pendingToolCallIDs?: ReadonlySet<string>;
	} = {},
) =>
	deriveAskUserQuestionState(
		parseMessagesWithMergedTools(messages, { pendingToolCallIDs }),
		liveTools,
		queuedMessages,
	);

// Only for call IDs that no other call reuses.
const responseTo = (state: ReturnType<typeof derive>, toolCallId: string) =>
	[...state.responseTextByTool].find(([tool]) => tool.id === toolCallId)?.[1];

const reusedCallStartedAt = "2026-01-01T00:02:00Z";

const reusingCalls = [
	{
		source: "a persisted call",
		deriveAfter: (
			messages: ChatMessage[],
			queuedMessages: ChatQueuedMessage[] = [],
		) =>
			derive(
				[
					...messages,
					...questionStep("reused-call", {
						async: true,
						startedAt: reusedCallStartedAt,
					}),
				],
				{ queuedMessages },
			),
	},
	{
		source: "a live call",
		deriveAfter: (
			messages: ChatMessage[],
			queuedMessages: ChatQueuedMessage[] = [],
		) =>
			derive(messages, {
				queuedMessages,
				liveTools: [
					{
						id: "reused-call",
						name: "ask_user_question",
						status: "completed",
						isError: false,
						result: MockAsyncQuestionResult,
						startedAt: reusedCallStartedAt,
					},
				],
			}),
	},
];

describe("deriveAskUserQuestionState", () => {
	it("keeps an async question open after an unrelated user message", () => {
		const state = derive([
			...questionStep("async-call", { async: true }),
			userMessage("Also update the docs."),
		]);

		expect(state.latestTool?.id).toBe("async-call");
		expect(state.isLatestAnswered).toBe(false);
		expect(responseTo(state, "async-call")).toBeUndefined();
		expect(state.openAsyncQuestion?.id).toBe("async-call");
	});

	it("answers an async question with the message that names its call", () => {
		const state = derive([
			...questionStep("async-call", { async: true }),
			userMessage("Also update the docs."),
			userMessage(answerMessage("async-call")),
		]);

		expect(state.isLatestAnswered).toBe(true);
		expect(responseTo(state, "async-call")).toBe(answerMessage("async-call"));
		expect(state.openAsyncQuestion).toBeUndefined();
	});

	it("answers an async question when a chip follows the prefix line", () => {
		const content: ChatMessage["content"] = [
			{ type: "text", text: "Answer to ask_user_question call async-call:" },
			{
				type: "skill-invocation",
				skill_source: "project",
				skill_name: "triage",
			},
			{ type: "text", text: "Backend" },
		];
		const messages = questionStep("async-call", { async: true });

		const delivered = derive([
			...messages,
			{ ...MockChatMessage, id: nextMessageId++, role: "user", content },
		]);
		const queuedAnswer = derive(messages, {
			queuedMessages: [{ ...MockChatQueuedMessage, content }],
		});

		expect(delivered.isLatestAnswered).toBe(true);
		expect(responseTo(delivered, "async-call")).toBe(
			answerMessage("async-call"),
		);
		expect(responseTo(queuedAnswer, "async-call")).toBe(
			answerMessage("async-call"),
		);
	});

	it("answers an async question that inline comments precede", () => {
		const content: ChatMessage["content"] = [
			...(MockInlineComments.content?.slice(0, 2) ?? []),
			{ type: "text", text: answerMessage("async-call"), origin: "user" },
		];
		const messages = questionStep("async-call", { async: true });

		const delivered = derive([
			...messages,
			{ ...MockChatMessage, id: nextMessageId++, role: "user", content },
		]);
		const queuedAnswer = derive(messages, {
			queuedMessages: [{ ...MockChatQueuedMessage, content }],
		});

		expect(delivered.isLatestAnswered).toBe(true);
		expect(delivered.openAsyncQuestion).toBeUndefined();
		expect(responseTo(delivered, "async-call")).toBe(
			answerMessage("async-call"),
		);
		expect(responseTo(queuedAnswer, "async-call")).toBe(
			answerMessage("async-call"),
		);
	});

	it.each(["agent", "external", "automation"] as const)(
		"ends a blocking question without an answer on %s text",
		(origin) => {
			const state = derive([
				...questionStep("blocking-call"),
				{
					...userMessage(answerMessage("blocking-call")),
					content: [
						{ type: "text", text: answerMessage("blocking-call"), origin },
					],
				},
			]);

			expect(state.isLatestAnswered).toBe(true);
			expect(responseTo(state, "blocking-call")).toBeUndefined();
		},
	);

	it("ends a blocking question without an answer on mixed-origin text", () => {
		const state = derive([
			...questionStep("blocking-call"),
			{
				...userMessage("Backend"),
				content: [
					{ type: "text", text: "Backend", origin: "user" },
					{ type: "text", text: " Event data.", origin: "external" },
				],
			},
		]);

		expect(state.isLatestAnswered).toBe(true);
		expect(responseTo(state, "blocking-call")).toBeUndefined();
	});

	it("keeps an async question open after an agent's answer lookalike", () => {
		const state = derive(
			[
				...questionStep("async-call", { async: true }),
				{
					...userMessage(answerMessage("async-call")),
					content: [
						{
							type: "text",
							text: answerMessage("async-call"),
							origin: "agent",
						},
					],
				},
			],
			{
				queuedMessages: [
					{
						...queued(answerMessage("async-call")),
						content: [
							{
								type: "text",
								text: answerMessage("async-call"),
								origin: "external",
							},
						],
					},
				],
			},
		);

		expect(state.isLatestAnswered).toBe(false);
		expect(responseTo(state, "async-call")).toBeUndefined();
		expect(state.openAsyncQuestion?.id).toBe("async-call");
	});

	it("answers a question with a user-origin answer", () => {
		const state = derive([
			...questionStep("async-call", { async: true }),
			{
				...userMessage(answerMessage("async-call")),
				content: [
					{ type: "text", text: answerMessage("async-call"), origin: "user" },
				],
			},
		]);

		expect(state.isLatestAnswered).toBe(true);
		expect(responseTo(state, "async-call")).toBe(answerMessage("async-call"));
	});

	it("answers a blocking question with the next user message", () => {
		const state = derive([
			...questionStep("blocking-call"),
			userMessage("Frontend, please."),
		]);

		expect(state.latestTool?.id).toBe("blocking-call");
		expect(state.isLatestAnswered).toBe(true);
		expect(responseTo(state, "blocking-call")).toBe("Frontend, please.");
	});

	// A plan mode question ends the turn, and the turn end promotes a queued
	// answer to an earlier async call.
	it("keeps a blocking question open after an answer to an earlier call", () => {
		const state = derive([
			...questionStep("async-call", { async: true }),
			...questionStep("blocking-call"),
			userMessage(answerMessage("async-call")),
		]);

		expect(state.latestTool?.id).toBe("blocking-call");
		expect(state.isLatestAnswered).toBe(false);
		expect(responseTo(state, "blocking-call")).toBeUndefined();
		expect(responseTo(state, "async-call")).toBe(answerMessage("async-call"));
	});

	it.each([
		{
			outcome: "fails validation",
			laterCall: questionStep("later-call", { isError: true }),
			pendingToolCallIDs: undefined,
		},
		{
			outcome: "is still running",
			laterCall: [questionCall("later-call")],
			pendingToolCallIDs: new Set(["later-call"]),
		},
		{
			outcome: "never got a result",
			laterCall: [questionCall("later-call")],
			pendingToolCallIDs: undefined,
		},
	])(
		"keeps the question open when a later call $outcome",
		({ laterCall, pendingToolCallIDs }) => {
			const state = derive(
				[...questionStep("async-call", { async: true }), ...laterCall],
				{ pendingToolCallIDs },
			);

			expect(state.latestTool?.id).toBe("async-call");
			expect(state.isLatestAnswered).toBe(false);
		},
	);

	it("closes any question when the context is cleared", () => {
		const cleared = boundaryStep("chat_cleared");
		const asyncState = derive([
			...questionStep("async-call", { async: true }),
			...cleared,
		]);
		const blockingState = derive([
			...questionStep("blocking-call"),
			...cleared,
		]);

		expect(asyncState.openAsyncQuestion).toBeUndefined();
		expect(asyncState.isLatestAnswered).toBe(true);
		expect(blockingState.isLatestAnswered).toBe(true);
	});

	it("closes only a blocking question on a compaction", () => {
		const compacted = boundaryStep("chat_summarized");
		const asyncState = derive([
			...questionStep("async-call", { async: true }),
			...compacted,
		]);
		const blockingState = derive([
			...questionStep("blocking-call"),
			...compacted,
		]);

		expect(asyncState.openAsyncQuestion?.id).toBe("async-call");
		expect(asyncState.isLatestAnswered).toBe(false);
		expect(blockingState.isLatestAnswered).toBe(true);
	});

	it("records no answer for a blocking question that a compaction closed", () => {
		const state = derive([
			...questionStep("blocking-call"),
			...boundaryStep("chat_summarized"),
			userMessage("Go on."),
		]);

		expect(state.isLatestAnswered).toBe(true);
		expect(responseTo(state, "blocking-call")).toBeUndefined();
	});

	it("keeps a question open that the agent asks after a context boundary", () => {
		const boundaries = [
			...boundaryStep("chat_cleared"),
			...boundaryStep("chat_summarized"),
		];
		const asyncState = derive([
			...questionStep("old-call", { async: true }),
			...boundaries,
			...questionStep("async-call", { async: true }),
		]);
		const blockingState = derive([
			...boundaries,
			...questionStep("blocking-call"),
		]);

		expect(asyncState.openAsyncQuestion?.id).toBe("async-call");
		expect(blockingState.isLatestAnswered).toBe(false);
	});

	it("records a queued answer without marking it delivered", () => {
		const state = derive(questionStep("async-call", { async: true }), {
			queuedMessages: [
				queued("Unrelated follow-up"),
				queued(answerMessage("async-call")),
			],
		});

		expect(state.isLatestAnswered).toBe(false);
		expect(responseTo(state, "async-call")).toBe(answerMessage("async-call"));
		expect(state.openAsyncQuestion?.id).toBe("async-call");
	}); // A pending send's optimistic row disappears when the send fails, so it
	// must not mark the question answered: the form still has to show the
	// send's error.
	it("ignores a pending send row that answers the question", () => {
		const state = derive(questionStep("async-call", { async: true }), {
			queuedMessages: [
				{ ...queued(answerMessage("async-call")), id: Number.MAX_SAFE_INTEGER },
			],
		});

		expect(state.isLatestAnswered).toBe(false);
		expect(responseTo(state, "async-call")).toBeUndefined();
		expect(state.openAsyncQuestion?.id).toBe("async-call");
	});

	it("ignores a pending send message that answers the question", () => {
		const state = derive([
			...questionStep("async-call", { async: true }),
			{
				...userMessage(answerMessage("async-call")),
				id: Number.MAX_SAFE_INTEGER,
			},
		]);

		expect(state.isLatestAnswered).toBe(false);
		expect(responseTo(state, "async-call")).toBeUndefined();
		expect(state.openAsyncQuestion?.id).toBe("async-call");
	});

	it("leaves no async question open once a newer blocking one asks", () => {
		const state = derive([
			...questionStep("async-call", { async: true }),
			...questionStep("blocking-call"),
		]);

		expect(state.openAsyncQuestion).toBeUndefined();
	});

	it.each(reusingCalls)(
		"keeps an earlier answer on its own call when $source reuses its call ID",
		({ deriveAfter }) => {
			const state = deriveAfter([
				...questionStep("reused-call", { async: true }),
				userMessage(answerMessage("reused-call")),
			]);
			const [[answeredTool, answerText]] = state.responseTextByTool;

			expect(state.latestTool?.startedAt).toBe(reusedCallStartedAt);
			expect(state.isLatestAnswered).toBe(false);
			expect(state.responseTextByTool.size).toBe(1);
			expect(answeredTool).not.toBe(state.latestTool);
			expect(answerText).toBe(answerMessage("reused-call"));
		},
	);

	it.each(reusingCalls)(
		"gives a queued answer to $source that reuses its call ID only if it is newer",
		({ deriveAfter }) => {
			const answersWhenQueuedAt = (queuedAt: string) =>
				deriveAfter(questionStep("reused-call", { async: true }), [
					queued(answerMessage("reused-call"), queuedAt),
				]).responseTextByTool;

			expect(answersWhenQueuedAt("2026-01-01T00:01:00Z").size).toBe(0);
			expect(answersWhenQueuedAt("2026-01-01T00:03:00Z").size).toBe(1);
			const [answeredTool] = answersWhenQueuedAt("2026-01-01T00:03:00Z").keys();
			expect(answeredTool.startedAt).toBe(reusedCallStartedAt);
		},
	);

	it("lets only a valid finished live question supersede the persisted one", () => {
		const liveQuestion = (
			status: MergedTool["status"],
			isError = false,
		): MergedTool => ({
			id: "live-call",
			name: "ask_user_question",
			status,
			isError,
			result: MockAsyncQuestionResult,
		});
		const messages = questionStep("async-call", { async: true });

		expect(
			derive(messages, { liveTools: [liveQuestion("running")] }).latestTool?.id,
		).toBe("async-call");
		expect(
			derive(messages, { liveTools: [liveQuestion("error", true)] }).latestTool
				?.id,
		).toBe("async-call");
		expect(
			derive(messages, { liveTools: [liveQuestion("completed")] }).latestTool
				?.id,
		).toBe("live-call");
	});

	it("takes a question from the CLI once its bash call has a result", () => {
		const question = mockNestedCall(1, {
			tool_id: "builtin:ask_user_question",
			text: JSON.stringify(MockAsyncQuestionResult),
		});
		const openQuestionId = (messages: ChatMessage[]) =>
			deriveAskUserQuestionState(
				forkAttachNestedTools(
					parseMessagesWithMergedTools(messages),
					getNestedToolsByCall([question], []),
					"waiting",
				),
				[],
				[],
			).openAsyncQuestion?.id;
		const [prompt, bashCall, bashResult] = MockBashMessages;
		const requestId = question.key.request_id;

		expect(openQuestionId([prompt, bashCall])).toBeUndefined();
		expect(
			openQuestionId([
				prompt,
				bashCall,
				{
					...bashResult,
					content: bashResult.content?.map((part) =>
						part.type === "tool-result" ? { ...part, is_error: true } : part,
					),
				},
			]),
		).toBeUndefined();
		expect(openQuestionId(MockBashMessages)).toBe(requestId);
		expect(
			openQuestionId([
				...MockBashMessages,
				{
					...userMessage(
						`Answer to ask_user_question call ${requestId}:\nBackend first.`,
					),
					id: 4,
				},
			]),
		).toBeUndefined();
	});
});
