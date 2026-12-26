import { describe, expect, it } from "vitest";
import type {
	ChatMessage,
	ChatNestedCall,
	ChatStatus,
	ChatToolResultPart,
} from "#/api/typesGenerated";
import { MockMCPServerConfig } from "#/testHelpers/chatEntities";
import { MockPngBase64 } from "#/testHelpers/files";
import {
	MockBashMessages,
	mockNestedCall,
} from "#/testHelpers/forkNestedCalls";
import { MockSpawnCapacityFailure } from "#/testHelpers/forkSpawnFailures";
import { parseForkSpawnFailure } from "../ChatElements/tools/forkSpawnFailure";
import { toolRendererNames } from "../ChatElements/tools/Tool";
import { forkAttachNestedTools, getNestedToolsByCall } from "./forkNestedTools";
import {
	buildSubagentMaps,
	getPendingToolCallIDs,
	parseMessagesWithMergedTools,
} from "./messageParsing";

const toTool = (options: Parameters<typeof mockNestedCall>[1]) => {
	const [tools] = getNestedToolsByCall(
		[mockNestedCall(1, options)],
		[MockMCPServerConfig],
	).values();
	return tools[0];
};

describe("getNestedToolsByCall", () => {
	it.each([
		["builtin:read_file", "read_file", undefined],
		[
			`mcp:${MockMCPServerConfig.id}/read_file`,
			`${MockMCPServerConfig.slug}__read_file`,
			MockMCPServerConfig.id,
		],
		["mcp:deleted-server/read_file", "mcp__read_file", "deleted-server"],
		["mcp_workspace:docs/docs__search", "docs__search", undefined],
	])("names %s as a flat call", (tool_id, name, mcpServerConfigId) => {
		const tool = toTool({ tool_id });
		expect([tool.name, tool.mcpServerConfigId]).toEqual([
			name,
			mcpServerConfigId,
		]);
	});

	// The nested cards use the block list of flat calls, so a card works once
	// its tool has what a flat call has.
	it.each(toolRendererNames)(
		"gives the card of %s its input and result",
		(name) => {
			const input = { path: "/a.txt", files: [], title: "A" };
			const result = { file_id: "file", chat_id: "chat", files: [] };
			expect(
				toTool({
					tool_id: `builtin:${name}`,
					input,
					text: JSON.stringify(result),
				}),
			).toMatchObject({ name, args: input, result, status: "completed" });
		},
	);

	it.each([
		[
			"JSON",
			{
				tool_id: "builtin:create_workspace",
				text: '{"template_name":"docker","template_source":"chosen","template_reason":"Images"}',
			},
			{
				template_name: "docker",
				template_source: "chosen",
				template_reason: "Images",
			},
		],
		["other text", { text: "two templates" }, { output: "two templates" }],
		[
			"an error",
			{ error: { code: "tool_failed", message: "no access" } },
			{ error: "no access" },
		],
		[
			"a spawned agent",
			{
				tool_id: "builtin:spawn_agent",
				text: '{"chat_id":"c","model":"Claude Opus","reasoning_effort":"high"}',
			},
			{ chat_id: "c", model: "Claude Opus", reasoning_effort: "high" },
		],
		[
			"a subagent error",
			{
				tool_id: "builtin:spawn_agent",
				error: {
					code: "tool_failed",
					message: '{"error":"full","chat_id":"c"}',
				},
			},
			{ error: "full", chat_id: "c" },
		],
	] as const)("gives %s the shape of a flat result", (_, options, result) => {
		expect(toTool(options)).toMatchObject({ result });
	});

	it.each([
		["started", "running"],
		["associated", "running"],
		["completed", "completed"],
		["denied", "error"],
		["canceled", "error"],
		["uncertain", "error"],
	] as const)("shows a %s call as %s", (state, status) => {
		expect(toTool({ state })).toMatchObject({
			status,
			isError: status === "error",
		});
	});

	it("marks a call that a policy changed", () => {
		expect(toTool({ rewritten_by: "pre_tool_use" }).hookRewritten).toBe(true);
		expect(toTool({}).hookRewritten).toBe(false);
	});

	it("shows a failed tool as an error", () => {
		expect(
			toTool({ error: { code: "tool_failed", message: "no access" } }),
		).toMatchObject({ status: "error", isError: true });
	});

	it("shows a purged call without details", () => {
		expect(
			toTool({
				input: undefined,
				result: { content: undefined, notices: ["purged"] },
			}),
		).toMatchObject({
			status: "completed",
			args: undefined,
			result: undefined,
			forkNote: "Details are no longer stored.",
		});
	});

	it("does not take the placeholder of a large input for the input", () => {
		expect(
			toTool({ input: { omitted: "input too large", bytes: 70_000 } }),
		).toMatchObject({
			args: undefined,
			forkNote: "The input was too large to store.",
		});
	});

	it.each([
		["that a policy changed", { rewritten_by: "pre_tool_use" }],
		["that can still change", { state: "started" }],
	] as const)("shows only the paths of a file input %s", (_, options) => {
		expect(
			toTool({
				tool_id: "builtin:write_file",
				input: { path: "/a.txt", content: "original" },
				...options,
			}).args,
		).toEqual({ path: "/a.txt" });
		expect(
			toTool({
				tool_id: "builtin:edit_files",
				input: {
					files: [{ path: "/a.txt", edits: [{ search: "a", replace: "b" }] }],
				},
				...options,
			}).args,
		).toEqual({ files: [{ path: "/a.txt", edits: [] }] });
	});

	it("does not show the diff that a changed input wrote", () => {
		expect(
			toTool({
				tool_id: "builtin:edit_files",
				input: { files: [{ path: "/a.txt", edits: [] }] },
				text: '{"files":[{"path":"/b.txt","diff":"written"}]}',
				rewritten_by: "pre_tool_use",
			}),
		).toMatchObject({ hookRewritten: true, result: undefined });
	});

	it("orders the calls by start time", () => {
		const calls = [mockNestedCall(3), mockNestedCall(1), mockNestedCall(2)];
		const [tools] = getNestedToolsByCall(calls, []).values();
		expect(tools.map(({ id }) => id)).toEqual(
			[1, 2, 3].map((n) => mockNestedCall(n).key.request_id),
		);
	});
});

describe("forkAttachNestedTools", () => {
	const mcpServers = [MockMCPServerConfig];
	const entries = parseMessagesWithMergedTools(MockBashMessages);

	it("returns the same entries without nested calls", () => {
		expect(forkAttachNestedTools(entries, new Map(), "waiting")).toBe(entries);
	});

	it("joins by message and call, so a reused call ID does not match", () => {
		const attached = forkAttachNestedTools(
			entries,
			getNestedToolsByCall(
				[
					mockNestedCall(1),
					mockNestedCall(2, { messageID: 9 }),
					mockNestedCall(3, { bashCallID: "call-other" }),
				],
				[],
			),
			"waiting",
		);
		const [bash] = attached[1].parsed.tools;
		expect(bash.forkNestedCalls?.map(({ id }) => id)).toEqual([
			mockNestedCall(1).key.request_id,
		]);
		expect(attached[0]).toBe(entries[0]);
	});

	const attachTo = (
		messages: ChatMessage[],
		calls: ChatNestedCall[],
		status: ChatStatus,
	) =>
		forkAttachNestedTools(
			parseMessagesWithMergedTools(messages, {
				pendingToolCallIDs: getPendingToolCallIDs(messages, status),
			}),
			getNestedToolsByCall(calls, []),
			status,
		)[1].parsed.tools[0];

	describe("a result that the journal dropped", () => {
		const attachDropped = (options: Parameters<typeof mockNestedCall>[1]) =>
			attachTo(
				MockBashMessages,
				[mockNestedCall(1, { ...options, result: { content: undefined } })],
				"waiting",
			);

		it.each([
			"ask_user_question",
			"propose_plan",
			"spawn_agent",
			"run_workflow",
			"create_workspace",
		])("is the bash result for %s", (name) => {
			const bash = attachDropped({ tool_id: `builtin:${name}` });
			expect(bash.forkNestedCalls?.[0].result).toBe(bash.result);
		});

		it("keeps the note when the input is gone too", () => {
			const getNote = (name: string) =>
				attachDropped({ tool_id: `builtin:${name}`, input: undefined })
					.forkNestedCalls?.[0].forkNote;
			expect(getNote("spawn_agent")).toBe("Details are no longer stored.");
			expect(getNote("propose_plan")).toBeUndefined();
		});

		it("stays away for a tool that a script can run", () => {
			const { forkNestedCalls } = attachDropped({});
			expect(forkNestedCalls?.[0].result).toBeUndefined();
		});

		it("stays away when it would show the questions of a policy", () => {
			const { forkNestedCalls } = attachDropped({
				tool_id: "builtin:ask_user_question",
				input: undefined,
				rewritten_by: "pre_tool_use",
			});
			expect(forkNestedCalls?.[0].result).toBeUndefined();
		});
	});

	it("keeps the entry with a filled in question when another call changes", () => {
		const calls = [
			mockNestedCall(1),
			mockNestedCall(2, {
				tool_id: "builtin:ask_user_question",
				result: { content: undefined },
			}),
		];
		const attach = (...others: ChatNestedCall[]) =>
			forkAttachNestedTools(
				entries,
				getNestedToolsByCall([...calls, ...others], mcpServers),
				"waiting",
			)[1];
		expect(attach(mockNestedCall(3, { messageID: 12 }))).toBe(attach());
	});

	it("gives the title of a child agent that a command spawned", () => {
		const attached = forkAttachNestedTools(
			entries,
			getNestedToolsByCall(
				[
					mockNestedCall(1, {
						tool_id: "builtin:spawn_agent",
						input: { title: "Review the API" },
						text: '{"chat_id":"child-chat"}',
					}),
				],
				[],
			),
			"waiting",
		);
		expect(buildSubagentMaps(attached).titles).toEqual(
			new Map([["child-chat", "Review the API"]]),
		);
	});

	// The CLI error around the nested one says retryable: false. The card must
	// show the inner value.
	it("gives a failed spawn the same typed error nested and flat", () => {
		const args = { prompt: "Go.", title: "Docs", chat_id: "other-chat" };
		const nested = forkAttachNestedTools(
			entries,
			getNestedToolsByCall(
				[
					mockNestedCall(1, {
						tool_id: "builtin:spawn_agent",
						input: args,
						error: {
							code: "tool_failed",
							message: JSON.stringify(MockSpawnCapacityFailure),
						},
					}),
				],
				[],
			),
			"waiting",
		);
		const [, call, result] = MockBashMessages;
		const flat = parseMessagesWithMergedTools([
			{
				...call,
				content: [
					{
						type: "tool-call",
						tool_call_id: "call-spawn",
						tool_name: "spawn_agent",
						args,
					},
				],
			},
			{
				...result,
				content: [
					{
						type: "tool-result",
						tool_call_id: "call-spawn",
						tool_name: "spawn_agent",
						result: MockSpawnCapacityFailure,
						is_error: true,
					},
				],
			},
		]);
		for (const [parsed, tool] of [
			[nested, nested[1].parsed.tools[0].forkNestedCalls?.[0]],
			[flat, flat[0].parsed.tools[0]],
		] as const) {
			expect(tool).toMatchObject({ status: "error", isError: true });
			expect(parseForkSpawnFailure(tool?.result)).toMatchObject({
				code: "capacity_exceeded",
				retryable: true,
				limit: 1,
				nextStep: MockSpawnCapacityFailure.next_step,
			});
			expect(
				buildSubagentMaps(parsed, { forkSpawnFailures: true }).titles,
			).toEqual(new Map());
			expect(buildSubagentMaps(parsed).titles).toEqual(
				new Map([["other-chat", "Docs"]]),
			);
		}
	});

	it("marks the cards of a process that a nested call killed", () => {
		const [prompt, bashCall, bashResult] = MockBashMessages;
		const messages = [
			prompt,
			bashCall,
			{
				...bashResult,
				content: bashResult.content?.map((part) =>
					part.type === "tool-result"
						? { ...part, result: { background_process_id: "process-1" } }
						: part,
				),
			},
		];
		const getSignals = (process_id: string) => {
			const { killedBySignal, forkNestedCalls } = attachTo(
				messages,
				[
					mockNestedCall(1, {
						tool_id: "builtin:process_output",
						input: { process_id: "process-1" },
					}),
					mockNestedCall(2, {
						tool_id: "builtin:process_signal",
						input: { process_id, signal: "kill" },
						text: '{"success":true}',
					}),
				],
				"waiting",
			);
			return [
				killedBySignal,
				...(forkNestedCalls ?? []).map((call) => call.killedBySignal),
			];
		};
		expect(getSignals("process-1")).toEqual(["kill", "kill", undefined]);
		expect(getSignals("process-2")).toEqual([undefined, undefined, undefined]);
	});

	describe("the notices of the server", () => {
		const notice = "the tool returned image/png media, which scripts lack";
		const getNote = (
			resultPart: Partial<ChatToolResultPart>,
			options: Parameters<typeof mockNestedCall>[1] = {},
		) => {
			const [prompt, bashCall, bashResult] = MockBashMessages;
			const messages = [
				prompt,
				bashCall,
				{
					...bashResult,
					content: bashResult.content?.map((part) =>
						part.type === "tool-result" ? { ...part, ...resultPart } : part,
					),
				},
			];
			const call = mockNestedCall(1, {
				tool_id: "builtin:view_image",
				result: { notices: [notice] },
				...options,
			});
			return attachTo(messages, [call], "waiting").forkNestedCalls?.[0]
				.forkNote;
		};
		const image = {
			is_media: true,
			result: { data: MockPngBase64, mime_type: "image/png", text: "{}" },
		};

		it("show when the bash card has no image", () => {
			expect(getNote({})).toBe(notice);
			expect(getNote({ ...image, is_media: false })).toBe(notice);
		});

		it("do not show next to the image", () => {
			expect(getNote(image)).toBeUndefined();
			expect(getNote(image, { rewritten_by: "pre_tool_use" })).toBe(
				"A policy changed the input. The card shows the original.",
			);
		});
	});

	it("says when an open command misses live updates", () => {
		const getNote = (call: ChatNestedCall, isWatchPaused: boolean) =>
			forkAttachNestedTools(
				entries,
				getNestedToolsByCall([call], []),
				"waiting",
				isWatchPaused,
			)[1].parsed.tools[0].forkNote;
		const open = mockNestedCall(1, { state: "started" });
		const note = "Live updates are paused. They will catch up.";
		expect(getNote(open, true)).toBe(note);
		expect(getNote(open, false)).toBeUndefined();
		expect(getNote(mockNestedCall(1), true)).toBeUndefined();
	});

	it("says when a command waits for a connected client", () => {
		const pending = MockBashMessages.slice(0, 2);
		expect(attachTo(pending, [], "requires_action").forkNote).toBe(
			"Waiting for a connected client.",
		);
		expect(attachTo(pending, [], "running").forkNote).toBeUndefined();
	});
});
