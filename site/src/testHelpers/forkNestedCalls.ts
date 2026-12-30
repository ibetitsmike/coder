import type {
	ChatMessage,
	ChatNestedCall,
	ForkCLICallResult,
	ForkCLIError,
	ForkCLIEventState,
} from "#/api/typesGenerated";
import { MockChatMessage } from "./chatEntities";

const requestID = (n: number) =>
	`00000000-0000-4000-8000-${n.toString().padStart(12, "0")}`;

const mockTime = (seconds: number) =>
	new Date(Date.UTC(2026, 2, 9, 23, 59, seconds)).toISOString();

type MockNestedCallOptions = Partial<
	Omit<ChatNestedCall, "key" | "result" | "state">
> & {
	/** Only events have the state delivery. */
	state?: Exclude<ForkCLIEventState, "delivery">;
	/** The text the tool returned. */
	text?: string;
	error?: Pick<ForkCLIError, "code" | "message">;
	result?: Partial<ForkCLICallResult>;
	messageID?: number;
	bashCallID?: string;
};

/** A completed nested call. n is its place in the start order. */
export const mockNestedCall = (
	n: number,
	{
		text = '{"templates":[{"name":"docker"}],"count":1}',
		error,
		result,
		state = "completed",
		messageID = 2,
		bashCallID = "call-bash",
		...call
	}: MockNestedCallOptions = {},
): ChatNestedCall => {
	const isOpen = state === "started" || state === "associated";
	const toolID = call.tool_id ?? "builtin:list_templates";
	return {
		key: {
			organization_id: "organization-id",
			chat_id: MockChatMessage.chat_id,
			assistant_message_id: messageID,
			provider_call_id: bashCallID,
			request_id: requestID(n),
		},
		tool_id: toolID,
		state,
		seq: isOpen ? 1 : 2,
		associations: [],
		input: {},
		deliveries: 0,
		created_at: mockTime(n),
		...(isOpen
			? {}
			: {
					finished_at: mockTime(n + 1),
					result: {
						version: "coder-tool/v1",
						request_id: requestID(n),
						tool_id: toolID,
						status:
							state === "completed" ? (error ? "error" : "completed") : state,
						...(error
							? { error: { exit_code: 1, retryable: false, ...error } }
							: { content: [{ type: "text", text }] }),
						...result,
					},
				}),
		...call,
	};
};

/** A user turn that ran one bash command. */
export const MockBashMessages: ChatMessage[] = [
	{
		...MockChatMessage,
		id: 1,
		role: "user",
		content: [{ type: "text", text: "Which templates can I use?" }],
	},
	{
		...MockChatMessage,
		id: 2,
		role: "assistant",
		content: [
			{
				type: "tool-call",
				tool_call_id: "call-bash",
				tool_name: "bash",
				args: {
					command: "coder tool list_templates | jq -r '.templates[].name'",
					description: "List the template names",
				},
				created_at: mockTime(0),
			},
		],
	},
	{
		...MockChatMessage,
		id: 3,
		role: "tool",
		content: [
			{
				type: "tool-result",
				tool_call_id: "call-bash",
				tool_name: "bash",
				result: {
					success: true,
					output: "docker\nkubernetes",
					exit_code: 0,
					wall_duration_ms: 2400,
				},
				created_at: mockTime(9),
			},
		],
	},
];
