import type * as TypesGen from "#/api/typesGenerated";
import { asRecord, asString } from "../ChatElements/runtimeTypeUtils";
import { isSubagentToolName } from "../ChatElements/tools/subagentDescriptor";
import { parseJSON, parseMediaToolResult } from "../ChatElements/tools/utils";
import { getForkInnerFields } from "./forkInnerResult";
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
		call.user_result ??
		(call.result && !(hidesContent && !isError)
			? parseResult(identity.name, call.result)
			: undefined);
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
		// Without the input the details are gone, and the note says so.
		forkNotices: call.input === undefined ? undefined : call.result?.notices,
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
	return byCall;
};

/** Each tool, followed by the tools that it called. */
export const withNestedTools = (tools: readonly MergedTool[]): MergedTool[] =>
	tools.flatMap((tool) => [tool, ...(tool.forkNestedCalls ?? [])]);

const isSameList = (
	a: readonly MergedTool[],
	b: readonly MergedTool[] | undefined,
): boolean =>
	a.length === b?.length && a.every((tool, index) => tool === b[index]);

const getStableList = (tools: readonly MergedTool[]): readonly MergedTool[] => {
	const cached = cachedLists.get(tools[0]);
	if (cached && isSameList(tools, cached)) {
		return cached;
	}
	cachedLists.set(tools[0], tools);
	return tools;
};

type AttachedFields = Pick<MergedTool, "forkNote" | "killedBySignal"> &
	Partial<
		Pick<
			MergedTool,
			"forkNestedCalls" | "result" | "reasoning" | "status" | "isError"
		>
	>;

const hasFields = (tool: MergedTool, fields: AttachedFields): boolean =>
	(Object.keys(fields) as (keyof AttachedFields)[]).every(
		(key) => tool[key] === fields[key],
	);

const cachedCopies = new WeakMap<MergedTool, MergedTool>();

/** Returns the tool, or its last copy, when it has the fields already. */
const withFields = (tool: MergedTool, fields: AttachedFields): MergedTool => {
	if (hasFields(tool, fields)) {
		return tool;
	}
	const cached = cachedCopies.get(tool);
	if (cached && hasFields(cached, fields)) {
		return cached;
	}
	const copy = { ...tool, ...fields };
	cachedCopies.set(tool, copy);
	return copy;
};

/** The result of these holds all that their card shows. */
const USER_CONTROL_TOOLS: ReadonlySet<string> = new Set([
	"ask_user_question",
	"propose_plan",
]);

/**
 * Only a bash call of their own runs these, never a script. The names are
 * those of forkCLIStandaloneCLI in coderd/x/chatd/fork_cli_catalog.go.
 */
const WHOLE_CALL_TOOLS: ReadonlySet<string> = new Set([
	...USER_CONTROL_TOOLS,
	"Task",
	"acp_interrupt_agent",
	"acp_message_agent",
	"acp_spawn_agent",
	"acp_wait_agent",
	"advisor",
	"archive_agent",
	"await_workflow",
	"consolidate_memory",
	"create_workspace",
	"delete_memory",
	"edit_memory",
	"interrupt_agent",
	"list_agents",
	"list_family_chats",
	"list_workflows",
	"list_workspaces",
	"manage_automations",
	"message_agent",
	"message_family_chat",
	"new_context",
	"notify_user",
	"read_chat_transcript",
	"read_memory",
	"recall_memory",
	"request_workspace",
	"run_workflow",
	"save_memory",
	"schedule_wakeup",
	"search_chats",
	"spawn_agent",
	"start_workspace",
	"stop_workspace",
	"wait_agent",
	"wait_for_events",
	"workflow_report",
]);

/**
 * The journal drops large and old results. A bash call that ran one of the
 * whole-call tools has the result of that tool, so a question, a plan or a
 * link never disappears.
 */
const getBashResult = (nested: MergedTool, bash: MergedTool): unknown => {
	const isDropped =
		WHOLE_CALL_TOOLS.has(nested.name) &&
		nested.status === "completed" &&
		nested.result === undefined;
	// Without the original input the card would show the questions of the
	// result, which are the changed ones.
	const showsChangedInput =
		nested.name === "ask_user_question" &&
		nested.hookRewritten &&
		nested.args === undefined;
	return isDropped && !showsChangedInput && !bash.isError
		? bash.result
		: undefined;
};

type Signals = ReadonlyMap<string, MergedTool["killedBySignal"]>;

const getSignals = (tools: readonly MergedTool[]): Signals =>
	new Map(
		tools.flatMap(({ name, args, result }) => {
			const input = asRecord(args);
			const signal = input?.signal;
			return name === "process_signal" &&
				asRecord(result)?.success === true &&
				(signal === "kill" || signal === "terminate")
				? [[asString(input?.process_id), signal] as const]
				: [];
		}),
	);

const PROCESS_TOOLS: ReadonlySet<string> = new Set([
	"execute",
	"bash",
	"process_output",
]);

/** The parser handles the signals of direct calls to direct calls only. */
const getKilledBySignal = (
	{ name, args, result, killedBySignal }: MergedTool,
	signals: Signals,
): MergedTool["killedBySignal"] => {
	if (killedBySignal || !PROCESS_TOOLS.has(name)) {
		return killedBySignal;
	}
	const output = asRecord(result);
	return signals.get(
		asString(output?.background_process_id) ||
			asString(output?.process_id) ||
			asString(asRecord(args)?.process_id),
	);
};

type AttachContext = {
	nestedTools: NestedToolsByCall;
	signals: Signals;
	isWaitingForClient: boolean;
	isWatchPaused: boolean;
};

/** What an open bash call waits for, or nothing once it and its calls ended. */
const getBashNote = (
	{ name, status }: MergedTool,
	nested: readonly MergedTool[] | undefined,
	{ isWaitingForClient, isWatchPaused }: AttachContext,
): string | undefined => {
	const isRunning = name === "bash" && status === "running";
	const notes: string[] = [];
	if (isWaitingForClient && isRunning) {
		notes.push("Waiting for a connected client.");
	}
	if (
		isWatchPaused &&
		(isRunning || nested?.some((call) => call.status === "running"))
	) {
		notes.push("Live updates are paused. They will catch up.");
	}
	return notes.join(" ") || undefined;
};

/**
 * An image shows on the bash card, but the journal says that the command did
 * not get it. The bash card has the right notices in its output.
 */
const getNestedNote = (
	{ forkNote, forkNotices = [] }: MergedTool,
	bash: MergedTool,
): string | undefined => {
	const showsImage =
		bash.isMedia === true && parseMediaToolResult(bash.result) !== null;
	const notes = [forkNote, ...(showsImage ? [] : forkNotices)];
	return notes.filter(Boolean).join(" ") || undefined;
};

const attachToTool = (
	tool: MergedTool,
	messageId: number,
	context: AttachContext,
): MergedTool => {
	const { nestedTools, signals } = context;
	const nested = nestedTools
		.get(getBashCallKey(messageId, tool.id))
		?.map((call) => {
			const bashResult = getBashResult(call, tool);
			const isComplete =
				bashResult !== undefined &&
				(call.args !== undefined || USER_CONTROL_TOOLS.has(call.name));
			return withFields(call, {
				result: bashResult ?? call.result,
				forkNote:
					isComplete && !call.hookRewritten
						? undefined
						: getNestedNote(call, tool),
				killedBySignal: getKilledBySignal(call, signals),
				...getForkInnerFields(call, tool),
			});
		});
	return withFields(tool, {
		forkNestedCalls: nested && getStableList(nested),
		forkNote: getBashNote(tool, nested, context),
		killedBySignal: getKilledBySignal(tool, signals),
	});
};

const attachToEntry = (
	entry: ParsedMessageEntry,
	context: AttachContext,
): ParsedMessageEntry => {
	const { message, parsed } = entry;
	const tools = parsed.tools.map((tool) =>
		attachToTool(tool, message.id, context),
	);
	const known = [entry, cachedEntries.get(entry)].find((candidate) =>
		isSameList(tools, candidate?.parsed.tools),
	);
	if (known) {
		return known;
	}
	const attached = { ...entry, parsed: { ...parsed, tools } };
	cachedEntries.set(entry, attached);
	return attached;
};

/**
 * Puts the nested tools on their bash call, with what they, the chat's status
 * and the watch say about it. Other entries stay the same.
 */
export const forkAttachNestedTools = (
	entries: ParsedMessageEntry[],
	nestedTools: NestedToolsByCall,
	chatStatus: TypesGen.ChatStatus | null,
	isWatchPaused = false,
): ParsedMessageEntry[] => {
	const isWaitingForClient = chatStatus === "requires_action";
	if (nestedTools.size === 0 && !isWaitingForClient && !isWatchPaused) {
		return entries;
	}
	const context = {
		nestedTools,
		signals: getSignals([
			...entries.flatMap(({ parsed }) => parsed.tools),
			...Array.from(nestedTools.values()).flat(),
		]),
		isWaitingForClient,
		isWatchPaused,
	};
	return entries.map((entry) => attachToEntry(entry, context));
};
