import type { ChatMessage } from "#/api/typesGenerated";
import { MockChatMessage } from "./chatEntities";

export const MockBashStartCallID = "call-bash-start";
export const MockBashTestCallID = "call-bash-test";

const mockTime = (seconds: number) =>
	new Date(Date.UTC(2026, 2, 9, 23, 59, 47 + seconds)).toISOString();

/**
 * One step with two bash calls. The server refuses start_workspace beside
 * another call and saves that with the step. The result of the other command
 * is the last message.
 */
export const MockBashStartMessages: [
	user: ChatMessage,
	assistant: ChatMessage,
	refusal: ChatMessage,
	result: ChatMessage,
] = [
	{
		...MockChatMessage,
		id: 1,
		role: "user",
		created_at: mockTime(0),
		content: [{ type: "text", text: "Start my workspace and run the tests" }],
	},
	{
		...MockChatMessage,
		id: 2,
		role: "assistant",
		created_at: mockTime(1),
		content: [
			{
				type: "tool-call",
				tool_call_id: MockBashStartCallID,
				tool_name: "bash",
				args: {
					command: "coder tool start_workspace",
					description: "Start the workspace",
				},
				created_at: mockTime(1),
			},
			{
				type: "tool-call",
				tool_call_id: MockBashTestCallID,
				tool_name: "bash",
				args: { command: "go test ./...", description: "Run the tests" },
				created_at: mockTime(1),
			},
		],
	},
	{
		...MockChatMessage,
		id: 3,
		role: "tool",
		created_at: mockTime(2),
		content: [
			{
				type: "tool-result",
				tool_call_id: MockBashStartCallID,
				tool_name: "bash",
				result: {
					error:
						"start_workspace runs on the server, so it must be the only tool call of its step. Call it again alone.",
				},
				is_error: true,
				created_at: mockTime(2),
			},
		],
	},
	{
		...MockChatMessage,
		id: 4,
		role: "tool",
		created_at: mockTime(9),
		content: [
			{
				type: "tool-result",
				tool_call_id: MockBashTestCallID,
				tool_name: "bash",
				result: {
					success: true,
					output: "ok  \texample.com/app\t0.41s",
					exit_code: 0,
					wall_duration_ms: 7000,
				},
				created_at: mockTime(9),
			},
		],
	},
];
