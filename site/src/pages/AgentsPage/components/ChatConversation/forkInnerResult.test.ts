import { describe, expect, it } from "vitest";
import type {
	ChatMessage,
	ChatNestedCall,
	ChatToolResultPart,
} from "#/api/typesGenerated";
import {
	MockACPSessionArgs,
	MockACPTranscriptDeltas,
	MockACPWaitingResult,
	MockACPWaitResult,
} from "#/testHelpers/acp";
import {
	MockBashMessages,
	mockNestedCall,
} from "#/testHelpers/forkNestedCalls";
import { forkAttachNestedTools, getNestedToolsByCall } from "./forkNestedTools";
import { parseMessagesWithMergedTools } from "./messageParsing";
import { applyMessagePartToStreamState, buildStreamTools } from "./streamState";
import type { MergedTool, StreamState } from "./types";

/** The generated types give a JSON field string values only. */
const toJSON = (value: object): Record<string, string> =>
	JSON.parse(JSON.stringify(value));

const waitResult = {
	session_id: MockACPWaitResult.session_id,
	harness_id: MockACPWaitResult.harness_id,
	status: "idle",
	response: "All affected tests pass.",
};

const advisorArgs = { question: "Which index should I add?" };

type ResultPart = Omit<Partial<ChatToolResultPart>, "type" | "tool_call_id">;

const toPart = (part: ResultPart): ChatToolResultPart => ({
	type: "tool-result",
	tool_call_id: "call-bash",
	...part,
});

const getLiveResults = (parts: readonly ResultPart[]) =>
	parts.reduce<StreamState | null>(
		(state, part) => applyMessagePartToStreamState(state, toPart(part)),
		null,
	)?.toolResults;

/** The tool of the call after the live parts, or with a stored result. */
const getTool = (
	callPart: { tool_name: string; args: object } | undefined,
	calls: readonly ChatNestedCall[],
	{ live = [], stored }: { live?: readonly ResultPart[]; stored?: ResultPart },
): MergedTool => {
	const [prompt, bashCall, bashResult] = MockBashMessages;
	const messages: ChatMessage[] = [
		prompt,
		callPart
			? {
					...bashCall,
					content: [
						{
							type: "tool-call",
							tool_call_id: "call-bash",
							tool_name: callPart.tool_name,
							args: toJSON(callPart.args),
						},
					],
				}
			: bashCall,
		...(stored ? [{ ...bashResult, content: [toPart(stored)] }] : []),
	];
	return forkAttachNestedTools(
		parseMessagesWithMergedTools(messages, {
			pendingToolCallIDs: stored ? undefined : new Set(["call-bash"]),
			liveToolResults: getLiveResults(live),
		}),
		getNestedToolsByCall(calls, []),
		"running",
	)[1].parsed.tools[0];
};

const getCardFields = ({
	name,
	args,
	result,
	reasoning,
	status,
	isError,
}: MergedTool) => ({ name, args, result, reasoning, status, isError });

const waitDelta = (from: number, to?: number): ResultPart => ({
	tool_name: "acp_wait_agent",
	result_delta: MockACPTranscriptDeltas.slice(from, to).join(""),
});

const waitFinal: ResultPart = {
	tool_name: "acp_wait_agent",
	result: toJSON(MockACPWaitResult),
};

const openCall = (tool_id: string, input: unknown) =>
	mockNestedCall(1, { tool_id, input, state: "started" });

describe("a part of the tool that a bash call ran", () => {
	it.each([
		{
			name: "the first activity of an ACP agent",
			tool: "acp_wait_agent",
			args: MockACPSessionArgs,
			live: [waitDelta(0, 3)],
			want: {
				result: { messages: MockACPWaitingResult.messages },
				status: "running",
			},
		},
		{
			name: "the whole activity of an ACP agent",
			tool: "acp_wait_agent",
			args: MockACPSessionArgs,
			live: [waitDelta(0, 3), waitDelta(3), waitFinal],
			want: { result: MockACPWaitResult, status: "completed" },
		},
		{
			name: "the reasoning of the advisor",
			tool: "advisor",
			args: advisorArgs,
			live: [
				{ tool_name: "advisor", reasoning_delta: "The table " },
				{ tool_name: "advisor", reasoning_delta: "is large." },
			],
			want: { reasoning: "The table is large.", status: "running" },
		},
		{
			name: "the advice of the advisor",
			tool: "advisor",
			args: advisorArgs,
			live: [
				{ tool_name: "advisor", reasoning_delta: "The table is large." },
				{ tool_name: "advisor", result_delta: "Add an index." },
			],
			want: {
				result: "Add an index.",
				reasoning: "The table is large.",
				status: "running",
			},
		},
	])(
		"gives the nested card what a native card gets: $name",
		({ tool, args, live, want }) => {
			const native = getTool({ tool_name: tool, args }, [], { live });
			const bash = getTool(undefined, [openCall(`builtin:${tool}`, args)], {
				live,
			});
			expect(getCardFields(native)).toEqual({
				name: tool,
				args,
				isError: false,
				...want,
			});
			expect(bash.forkNestedCalls?.map(getCardFields)).toEqual([
				getCardFields(native),
			]);
			expect(native.forkInnerResult).toBeUndefined();
			expect(bash).toMatchObject({ name: "bash", status: want.status });
			expect([bash.result, bash.reasoning]).toEqual([undefined, undefined]);
		},
	);

	it("starts again after a reset", () => {
		const bash = getTool(
			undefined,
			[openCall("builtin:advisor", advisorArgs)],
			{
				live: [
					{ tool_name: "advisor", result_delta: "Drop the ta" },
					{ tool_name: "advisor", result_reset: true },
					{ tool_name: "advisor", result_delta: "Add an index." },
				],
			},
		);
		expect(bash.forkNestedCalls?.[0].result).toBe("Add an index.");
	});

	it("shows the stored activity of an interrupted wait on the nested card", () => {
		const canceled = mockNestedCall(1, {
			tool_id: "builtin:acp_wait_agent",
			input: MockACPSessionArgs,
			state: "canceled",
			error: { code: "canceled", message: "the turn was interrupted" },
		});
		const bash = getTool(undefined, [canceled], { stored: waitFinal });
		expect(bash.result).toBeUndefined();
		expect(bash.forkNestedCalls?.[0]).toMatchObject({
			result: MockACPWaitResult,
			status: "error",
		});
	});

	it("keeps the error on the bash card", () => {
		const bash = getTool(undefined, [], {
			stored: {
				...waitFinal,
				result: toJSON({ ...MockACPWaitResult, error: "Login expired." }),
				is_error: true,
			},
		});
		expect(bash).toMatchObject({
			result: { error: "Login expired." },
			isError: true,
		});
	});

	it("does not replace the result of a call that ended", () => {
		const ended = mockNestedCall(1, {
			tool_id: "builtin:advisor",
			input: advisorArgs,
			text: '{"type":"advice","advice":"Add an index."}',
		});
		const bash = getTool(undefined, [ended], {
			live: [
				{
					tool_name: "advisor",
					reasoning_delta: "Hm.",
					result_delta: "Add an",
				},
			],
		});
		const [nested] = bash.forkNestedCalls ?? [];
		expect(nested).toMatchObject({
			result: { type: "advice", advice: "Add an index." },
			status: "completed",
		});
		expect(nested.reasoning).toBeUndefined();
	});

	it("leaves the result of a command and of a part without a name alone", () => {
		const result = { output: "docker", exit_code: "0" };
		for (const tool_name of ["bash", undefined]) {
			const bash = getTool(undefined, [], { stored: { tool_name, result } });
			expect(bash.result).toEqual(result);
		}
	});

	it("stays off the bash card before the message is stored", () => {
		const parts = [
			{
				type: "tool-call" as const,
				tool_call_id: "call-bash",
				tool_name: "bash",
				args: { command: "coder tool acp_wait_agent" },
			},
			toPart(waitDelta(0, 3)),
		];
		const state = parts.reduce<StreamState | null>(
			applyMessagePartToStreamState,
			null,
		);
		const [bash] = buildStreamTools(state?.toolCalls, state?.toolResults);
		expect(bash).toMatchObject({ name: "bash", status: "running" });
		expect(bash.result).toBeUndefined();
	});
});

describe("the user result in the journal", () => {
	const finishedWait = (options: Parameters<typeof mockNestedCall>[1] = {}) =>
		mockNestedCall(1, {
			tool_id: "builtin:acp_wait_agent",
			input: MockACPSessionArgs,
			text: JSON.stringify(waitResult),
			...options,
		});
	const user_result = toJSON(MockACPWaitResult);
	const getNested = (call: ChatNestedCall) =>
		getTool(undefined, [call], {
			stored: {
				tool_name: "bash",
				result: { output: JSON.stringify(waitResult) },
			},
		}).forkNestedCalls?.[0];

	it("is the result of the card", () => {
		expect(getNested(finishedWait({ user_result }))).toMatchObject({
			result: MockACPWaitResult,
			status: "completed",
		});
	});

	it("is the result of a failed call too", () => {
		const error = { code: "tool_failed", message: "Login expired." } as const;
		expect(getNested(finishedWait({ user_result, error }))).toMatchObject({
			result: MockACPWaitResult,
			status: "error",
		});
	});

	it("falls back to the result of the model when it was too large", () => {
		expect(getNested(finishedWait())?.result).toEqual(waitResult);
	});
});
