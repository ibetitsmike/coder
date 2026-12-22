import type * as TypesGen from "#/api/typesGenerated";
import { asRecord, asString } from "../ChatElements/runtimeTypeUtils";
import { isSubagentToolName } from "../ChatElements/tools/subagentDescriptor";
import { parseJSON } from "../ChatElements/tools/utils";
import type { MergedTool, ParsedMessageEntry } from "./types";

/** The nested tools of each bash call, by getBashCallKey. */
export type NestedToolsByCall = ReadonlyMap<string, readonly MergedTool[]>;

/** A provider can reuse a call ID, so the message is part of the key. */
export const getBashCallKey = (messageId: number, toolCallId: string) =>
	`${messageId}/${toolCallId}`;

/**
 * The tool's name as a flat call has it, so an MCP tool never gets the card
 * of a builtin with the same name.
 */
const parseToolID = (
	toolID: string,
	mcpServers: readonly TypesGen.MCPServerConfig[],
): Pick<MergedTool, "name" | "mcpServerConfigId"> => {
	const [, source, scopedName] = /^([^:]*):(.*)$/s.exec(toolID) ?? [];
	if (!source?.startsWith("mcp")) {
		return { name: scopedName || toolID };
	}
	const slash = scopedName.indexOf("/");
	const scope = scopedName.slice(0, slash);
	const name = scopedName.slice(slash + 1);
	if (source === "mcp_workspace") {
		// The ID holds the routing name, which has the server name in it.
		return { name };
	}
	const slug = mcpServers.find(({ id }) => id === scope)?.slug ?? "mcp";
	return { name: `${slug}__${name}`, mcpServerConfigId: scope };
};

/** Gives the result the shape the server persists for a flat call. */
const parseResult = (
	name: string,
	result: TypesGen.ForkCLICallResult,
): unknown => {
	if (result.error) {
		const { message } = result.error;
		const parsed = isSubagentToolName(name) ? parseJSON(message) : undefined;
		return asRecord(parsed)?.error ? parsed : { error: message };
	}
	const [first] = result.content ?? [];
	if (!first) {
		return undefined;
	}
	if (first.type === "json") {
		return first.json;
	}
	const text = first.text ?? "";
	return parseJSON(text) ?? { output: text };
};

/** The journal stores this in place of an input above its size limit. */
const isOmittedInput = (input: unknown): boolean => {
	const record = asRecord(input);
	return (
		record !== null &&
		Object.keys(record).length === 2 &&
		typeof record.omitted === "string" &&
		typeof record.bytes === "number"
	);
};

const FILE_WRITE_TOOLS: ReadonlySet<string> = new Set([
	"write_file",
	"edit_files",
]);

/**
 * Keeps only the paths. Their cards build a diff from the input, which would
 * show content that was not written.
 */
const withoutFileContent = (input: unknown): unknown => {
	const record = asRecord(input);
	return Array.isArray(record?.files)
		? {
				files: record.files.map((file) => ({
					path: asRecord(file)?.path,
					edits: [],
				})),
			}
		: { path: record?.path };
};

const outcomeNotes: Partial<Record<TypesGen.ForkCLIEventState, string>> = {
	canceled: "Canceled",
	denied: "Denied",
	uncertain: "Outcome unknown",
};

const getNote = (
	call: TypesGen.ChatNestedCall,
	writesFiles: boolean,
): string | undefined => {
	const outcome = outcomeNotes[call.state];
	const notes: string[] = [];
	if (call.result && call.input === undefined) {
		if (outcome) {
			notes.push(`${outcome}.`);
		}
		notes.push("Details are no longer stored.");
	} else {
		if (outcome) {
			const reason = call.result?.error?.message;
			notes.push(reason ? `${outcome}: ${reason}.` : `${outcome}.`);
		}
		if (isOmittedInput(call.input)) {
			notes.push("The input was too large to store.");
		}
		if (call.rewritten_by) {
			notes.push(
				writesFiles
					? "A policy changed the input. The card shows only the original paths."
					: "A policy changed the input. The card shows the original.",
			);
		}
		notes.push(...(call.result?.notices ?? []));
	}
	return notes.join(" ") || undefined;
};

const toMergedTool = (
	call: TypesGen.ChatNestedCall,
	mcpServers: readonly TypesGen.MCPServerConfig[],
): MergedTool => {
	const identity = parseToolID(call.tool_id, mcpServers);
	const writesFiles = FILE_WRITE_TOOLS.has(identity.name);
	const input = isOmittedInput(call.input) ? undefined : call.input;
	const isOpen = call.state === "started" || call.state === "associated";
	const isError = !isOpen && call.result?.status !== "completed";
	// The result of edit_files has the diff of the changed input, which the
	// card must not show. An open call can still get a new input.
	const hidesContent = writesFiles && (isOpen || Boolean(call.rewritten_by));
	const result =
		call.result && !(hidesContent && !isError)
			? parseResult(identity.name, call.result)
			: undefined;
	const modelIntent = asString(asRecord(input)?.model_intent);
	return {
		...identity,
		id: call.key.request_id,
		args: hidesContent ? withoutFileContent(input) : input,
		result,
		isError,
		status: isOpen ? "running" : isError ? "error" : "completed",
		modelIntent: modelIntent || undefined,
		hookRewritten: Boolean(call.rewritten_by),
		startedAt: call.created_at,
		forkNote: getNote(call, writesFiles),
	};
};

type CachedTool = {
	mcpServers: readonly TypesGen.MCPServerConfig[];
	tool: MergedTool;
};

// One new call must not render the cards of every other call again, so the
// tool of a call, the tools of a bash call and the entry of a message keep
// their object until they change.
const cachedTools = new WeakMap<TypesGen.ChatNestedCall, CachedTool>();
const cachedLists = new WeakMap<MergedTool, readonly MergedTool[]>();
const cachedEntries = new WeakMap<ParsedMessageEntry, ParsedMessageEntry>();

const getMergedTool = (
	call: TypesGen.ChatNestedCall,
	mcpServers: readonly TypesGen.MCPServerConfig[],
): MergedTool => {
	const cached = cachedTools.get(call);
	if (cached?.mcpServers === mcpServers) {
		return cached.tool;
	}
	const tool = toMergedTool(call, mcpServers);
	cachedTools.set(call, { mcpServers, tool });
	return tool;
};

const getStableList = (tools: readonly MergedTool[]): readonly MergedTool[] => {
	const cached = cachedLists.get(tools[0]);
	if (
		cached?.length === tools.length &&
		cached.every((tool, index) => tool === tools[index])
	) {
		return cached;
	}
	cachedLists.set(tools[0], tools);
	return tools;
};

/** Groups the calls by the bash call that made them, in start order. */
export const getNestedToolsByCall = (
	calls: Iterable<TypesGen.ChatNestedCall>,
	mcpServers: readonly TypesGen.MCPServerConfig[],
): NestedToolsByCall => {
	const byCall = new Map<string, MergedTool[]>();
	const ordered = [...calls].sort(
		(a, b) =>
			Date.parse(a.created_at) - Date.parse(b.created_at) ||
			a.key.request_id.localeCompare(b.key.request_id),
	);
	for (const call of ordered) {
		const key = getBashCallKey(
			call.key.assistant_message_id,
			call.key.provider_call_id,
		);
		const tools = byCall.get(key) ?? [];
		tools.push(getMergedTool(call, mcpServers));
		byCall.set(key, tools);
	}
	return new Map(
		Array.from(byCall, ([key, tools]) => [key, getStableList(tools)]),
	);
};

/** Each tool, followed by the tools that it called. */
export const withNestedTools = (tools: readonly MergedTool[]): MergedTool[] =>
	tools.flatMap((tool) => [tool, ...(tool.forkNestedCalls ?? [])]);

const attachNestedTools = (
	entry: ParsedMessageEntry,
	nestedTools: NestedToolsByCall,
): ParsedMessageEntry => {
	const { message, parsed } = entry;
	const getNested = ({ id }: MergedTool) =>
		nestedTools.get(getBashCallKey(message.id, id));
	if (!parsed.tools.some(getNested)) {
		return entry;
	}
	const cached = cachedEntries.get(entry);
	if (
		cached?.parsed.tools.every(
			(tool) => tool.forkNestedCalls === getNested(tool),
		)
	) {
		return cached;
	}
	const tools = parsed.tools.map((tool) => {
		const forkNestedCalls = getNested(tool);
		return forkNestedCalls ? { ...tool, forkNestedCalls } : tool;
	});
	const attached = { ...entry, parsed: { ...parsed, tools } };
	cachedEntries.set(entry, attached);
	return attached;
};

/** Puts the nested tools on their bash call. Other entries stay the same. */
export const forkAttachNestedTools = (
	entries: ParsedMessageEntry[],
	nestedTools: NestedToolsByCall,
): ParsedMessageEntry[] =>
	nestedTools.size === 0
		? entries
		: entries.map((entry) => attachNestedTools(entry, nestedTools));
