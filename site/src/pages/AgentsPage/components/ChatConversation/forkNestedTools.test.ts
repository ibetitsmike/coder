import { describe, expect, it } from "vitest";
import { MockMCPServerConfig } from "#/testHelpers/chatEntities";
import {
	MockBashMessages,
	mockNestedCall,
} from "#/testHelpers/forkNestedCalls";
import { forkAttachNestedTools, getNestedToolsByCall } from "./forkNestedTools";
import { parseMessagesWithMergedTools } from "./messageParsing";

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

	it.each([
		["JSON", { text: '{"templates":[]}' }, { templates: [] }],
		["other text", { text: "two templates" }, { output: "two templates" }],
		[
			"an error",
			{ error: { code: "tool_failed", message: "no access" } },
			{ error: "no access" },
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
	const entries = parseMessagesWithMergedTools(MockBashMessages);

	it("returns the same entries without nested calls", () => {
		expect(forkAttachNestedTools(entries, new Map())).toBe(entries);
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
		);
		const [bash] = attached[1].parsed.tools;
		expect(bash.forkNestedCalls?.map(({ id }) => id)).toEqual([
			mockNestedCall(1).key.request_id,
		]);
		expect(attached[0]).toBe(entries[0]);
	});
});
