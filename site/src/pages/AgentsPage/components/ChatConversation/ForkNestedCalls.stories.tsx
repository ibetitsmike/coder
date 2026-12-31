import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, userEvent, within } from "storybook/test";
import { defaultUrlTransform } from "streamdown";
import { preferenceSettingsKey } from "#/api/queries/users";
import type * as TypesGen from "#/api/typesGenerated";
import {
	MockACPSessionArgs,
	MockACPTranscriptDeltas,
	MockACPWaitResult,
} from "#/testHelpers/acp";
import { MockMCPServerConfig } from "#/testHelpers/chatEntities";
import { MockPngBase64 } from "#/testHelpers/files";
import {
	MockBashMessages,
	mockNestedCall,
} from "#/testHelpers/forkNestedCalls";
import { MockSpawnCapacityFailure } from "#/testHelpers/forkSpawnFailures";
import { withDashboardProvider } from "#/testHelpers/storybook";
import { MessageScroller } from "#/vendor/message-scroller";
import { deriveAskUserQuestionState } from "./askUserQuestionState";
import { ConversationTimeline } from "./ConversationTimeline";
import { forkAttachNestedTools, getNestedToolsByCall } from "./forkNestedTools";
import { parseMessagesWithMergedTools } from "./messageParsing";
import {
	buildLiveStatus,
	MockAsyncQuestionResult,
	MockCollapsedShellPreferences,
	MockEmptyQuestionState,
	pinFixtureClock,
} from "./storyFixtures";
import { expandBlock } from "./storyPlay";
import { applyMessagePartToStreamState } from "./streamState";
import type { StreamState } from "./types";

type BashCallOptions = {
	args?: Record<string, string>;
	result?: Record<string, unknown>;
	isError?: boolean;
	/** The status of a chat whose command has no result yet. */
	pendingStatus?: "running" | "requires_action";
	isWatchPaused?: boolean;
	/** What the command's tool streamed so far. */
	liveParts?: readonly Omit<
		Partial<TypesGen.ChatToolResultPart>,
		"type" | "tool_call_id"
	>[];
	/** Replaces fields of the stored result. */
	resultPart?: Partial<TypesGen.ChatToolResultPart>;
};

const buildEntries = (
	calls: readonly TypesGen.ChatNestedCall[],
	{
		args,
		result,
		isError,
		pendingStatus,
		isWatchPaused,
		liveParts = [],
		resultPart,
	}: BashCallOptions = {},
) => {
	const messages = MockBashMessages.slice(0, pendingStatus ? 2 : 3).map(
		(message): TypesGen.ChatMessage => ({
			...message,
			content: message.content?.map((part) => {
				if (part.type === "tool-call" && args) {
					return { ...part, args };
				}
				if (part.type === "tool-result" && resultPart) {
					return { ...part, ...resultPart };
				}
				return part.type === "tool-result" && (result || isError)
					? { ...part, result: result ?? part.result, is_error: isError }
					: part;
			}),
		}),
	);
	const streamState = liveParts.reduce<StreamState | null>(
		(state, part) =>
			applyMessagePartToStreamState(state, {
				type: "tool-result",
				tool_call_id: "call-bash",
				...part,
			}),
		null,
	);
	return forkAttachNestedTools(
		parseMessagesWithMergedTools(messages, {
			liveToolResults: streamState?.toolResults,
			pendingToolCallIDs: pendingStatus ? new Set(["call-bash"]) : undefined,
		}),
		getNestedToolsByCall(calls, [MockMCPServerConfig]),
		pendingStatus ?? "waiting",
		isWatchPaused,
	);
};

const mockReadCall = (n: number, path: string) =>
	mockNestedCall(n, {
		tool_id: "builtin:read_file",
		input: { path },
		text: JSON.stringify({ content: "package main\n", total_lines: 1 }),
	});

const mockReadMainCall = mockReadCall(2, "/repo/main.go");
const mockReadGoModCall = mockReadCall(3, "/repo/go.mod");

const mockEditCall = mockNestedCall(4, {
	tool_id: "builtin:edit_files",
	input: {
		files: [
			{ path: "/repo/main.go", edits: [{ search: "old", replace: "new" }] },
		],
	},
	text: JSON.stringify({
		files: [
			{
				path: "/repo/main.go",
				diff: "--- a/repo/main.go\n+++ b/repo/main.go\n@@ -1 +1 @@\n-old\n+new\n",
			},
		],
	}),
});

const mockMixedCalls = [
	mockNestedCall(1),
	mockReadMainCall,
	mockReadGoModCall,
	mockEditCall,
	mockNestedCall(5, {
		tool_id: `mcp:${MockMCPServerConfig.id}/search_issues`,
		input: { query: "is:open" },
		text: "2 issues",
	}),
	mockNestedCall(6, {
		tool_id: "builtin:read_skill",
		input: { name: "deploy" },
		error: { code: "tool_failed", message: "skill not found" },
	}),
];

// A question, a plan or a call still running in an idle chat keeps its row out
// of the block. Those stories have nothing to open and replace this play.
const openSteps = expandBlock(/^(Work(ing|ed)|Completed)\b/);

const meta: Meta<typeof ConversationTimeline> = {
	title: "pages/AgentsPage/ChatConversation/ForkNestedCalls",
	component: ConversationTimeline,
	beforeEach: pinFixtureClock,
	play: openSteps,
	parameters: {
		queries: [
			{
				key: preferenceSettingsKey,
				data: MockCollapsedShellPreferences,
			},
		],
	},
	args: {
		organizationId: "organization-id",
		urlTransform: defaultUrlTransform,
		mcpServers: [MockMCPServerConfig],
		streamTools: [],
		liveStatus: buildLiveStatus(),
		subagentStatusOverrides: new Map(),
		subagentTitles: new Map(),
		subagentVariants: new Map(),
		isChatCompleted: true,
		showDesktopPreviews: false,
		hasActiveStream: false,
		isAwaitingFirstStreamChunk: false,
		chatStatus: "waiting",
		hasMoreMessages: false,
		askUserQuestionState: MockEmptyQuestionState,
		parsedMessages: buildEntries(mockMixedCalls),
	},
	decorators: [
		(Story) => (
			<MessageScroller.Provider autoScroll defaultScrollPosition="end">
				<div className="mx-auto w-full max-w-3xl p-4">
					<Story />
				</div>
			</MessageScroller.Provider>
		),
	],
};
export default meta;
type Story = StoryObj<typeof ConversationTimeline>;

export const Mixed: Story = {};

export const SpawnModelAndEffort: Story = {
	args: {
		parsedMessages: buildEntries(
			[
				mockNestedCall(1, {
					tool_id: "builtin:spawn_agent",
					input: {
						type: "general",
						title: "Fix the flaky test",
						prompt: "Fix it.",
					},
					text: JSON.stringify({
						chat_id: "6f1c2a4e-8b3d-4c5e-9f70-1a2b3c4d5e6f",
						status: "pending",
						title: "Fix the flaky test",
						type: "general",
						model: "Claude Opus",
						reasoning_effort: "high",
					}),
				}),
			],
			{
				args: {
					command:
						"coder tool spawn_agent --type general --title 'Fix the flaky test' --prompt 'Fix it.'",
					description: "Start an agent for the flaky test",
				},
			},
		),
	},
	parameters: { experiments: ["fork-child-defaults"] },
	decorators: [withDashboardProvider],
};

export const SpawnFailure: Story = {
	args: {
		parsedMessages: buildEntries(
			[
				mockNestedCall(1, {
					tool_id: "builtin:spawn_agent",
					input: {
						type: "general",
						title: "Rewrite the docs page",
						prompt: "Go.",
					},
					error: {
						code: "tool_failed",
						message: JSON.stringify(MockSpawnCapacityFailure),
					},
				}),
			],
			{
				args: {
					command:
						"coder tool spawn_agent --type general --title 'Rewrite the docs page' --prompt 'Go.'",
					description: "Start an agent for the docs page",
				},
				isError: true,
				result: { error: JSON.stringify(MockSpawnCapacityFailure) },
			},
		),
	},
	parameters: { experiments: ["fork-spawn-failures"] },
	decorators: [withDashboardProvider],
};

export const MixedMobile: Story = {
	parameters: {
		viewport: { defaultViewport: "mobile1" },
		pixel: { matrix: { viewports: ["phone"] } },
	},
};

// The failed call stays visible.
export const Collapsed: Story = {
	play: async (context) => {
		await openSteps(context);
		await userEvent.click(
			within(context.canvasElement).getByRole("button", {
				name: "6 tool calls",
			}),
		);
	},
};

export const CommandExpanded: Story = {
	play: async (context) => {
		await openSteps(context);
		await userEvent.click(
			within(context.canvasElement).getByRole("button", {
				name: "Expand command",
			}),
		);
	},
};

export const Running: Story = {
	args: {
		chatStatus: "running",
		parsedMessages: buildEntries(
			[
				mockNestedCall(1),
				mockNestedCall(2, {
					tool_id: "builtin:read_template",
					input: { template_id: "docker" },
					state: "started",
				}),
			],
			{ pendingStatus: "running" },
		),
	},
};

// The description streams after the command.
export const RunningWithoutDescription: Story = {
	args: {
		chatStatus: "running",
		parsedMessages: buildEntries([], {
			args: { command: "coder tool list_templates" },
			pendingStatus: "running",
		}),
	},
};

export const WaitingForClient: Story = {
	args: {
		chatStatus: "requires_action",
		parsedMessages: buildEntries([], { pendingStatus: "requires_action" }),
	},
	play: () => {},
};

export const LiveUpdatesPaused: Story = {
	args: {
		chatStatus: "running",
		parsedMessages: buildEntries(
			[
				mockNestedCall(1),
				mockNestedCall(2, {
					tool_id: "builtin:execute",
					input: { command: "make test" },
					state: "started",
				}),
			],
			{ pendingStatus: "running", isWatchPaused: true },
		),
	},
};

export const CommandWithoutNestedCalls: Story = {
	args: { parsedMessages: buildEntries([]) },
};

// Nothing can fold away, so the group has no toggle.
export const OnlyFailedCalls: Story = {
	args: {
		parsedMessages: buildEntries([
			mockNestedCall(1, {
				error: { code: "tool_failed", message: "no access" },
			}),
		]),
	},
};

/** A loop that lists the templates, with a failure every 25 calls. */
const mockManyCalls = Array.from({ length: 1000 }, (_, index) =>
	mockNestedCall(
		index + 1,
		index % 25 === 24
			? { error: { code: "tool_failed", message: "no access" } }
			: {},
	),
);

export const ManyCalls: Story = {
	args: { parsedMessages: buildEntries(mockManyCalls) },
};

export const ManyCallsExpanded: Story = {
	args: ManyCalls.args,
	play: async (context) => {
		await openSteps(context);
		await userEvent.click(
			within(context.canvasElement).getByRole("button", {
				name: "1,000 tool calls, 40 failed",
			}),
		);
	},
};

export const Outcomes: Story = {
	args: {
		parsedMessages: buildEntries([
			mockNestedCall(1, {
				tool_id: "builtin:write_file",
				input: { path: "/repo/main.go", content: "package main\n" },
				state: "denied",
				error: { code: "denied", message: "plan mode allows no writes" },
			}),
			mockNestedCall(2, {
				tool_id: "builtin:read_template",
				state: "canceled",
				error: { code: "canceled", message: "the turn was interrupted" },
			}),
			mockNestedCall(3, {
				tool_id: "builtin:process_signal",
				state: "uncertain",
				error: { code: "uncertain", message: "the call was lost" },
			}),
			mockNestedCall(4, {
				tool_id: "builtin:process_list",
				input: undefined,
				result: { content: undefined },
			}),
			mockNestedCall(5, {
				tool_id: "builtin:write_file",
				input: { path: "/repo/main.go", content: "package main\n" },
				rewritten_by: "pre_tool_use",
			}),
			mockNestedCall(6, {
				tool_id: "builtin:write_file",
				input: { omitted: "input too large", bytes: 90_000 },
			}),
			mockNestedCall(7, {
				tool_id: "builtin:read_file",
				input: { path: "/repo/big.log" },
				result: {
					content: undefined,
					notices: ["the result was not stored: 300000 bytes"],
				},
			}),
		]),
	},
};

export const CommandFailed: Story = {
	args: {
		parsedMessages: buildEntries([mockNestedCall(1)], {
			result: { error: "exit status 1", output: "jq: not found" },
			isError: true,
		}),
	},
};

const mockLegacyAgentNote =
	"This workspace agent is older than this server: it ran the command with sh and kept no log, so only the output in this result is kept. A restart of the workspace updates the agent.";
const mockUnbridgedAgentNote =
	"`coder tool` does not work inside a script on this workspace agent. A restart of the workspace updates the agent. To call a tool, run one `coder tool` command alone in the bash call, without a pipe and without async_after_ms, and the server runs it. That works for a tool call whose input is inline, as flags or as `--json '<object>'`, and for `coder tool list`, `coder tool whoami` and `coder tool <name> --help`. Input from `@file` or `--json -` needs a script, so it does not work on this agent.";

export const OutdatedAgent: Story = {
	args: {
		parsedMessages: buildEntries([], {
			result: {
				output: "sh: 1: coder: not found",
				exit_code: 127,
				note: `${mockUnbridgedAgentNote}\n${mockLegacyAgentNote}`,
			},
		}),
	},
};

export const OutdatedAgentWithoutOutput: Story = {
	args: {
		parsedMessages: buildEntries([], {
			args: { command: "mkdir -p build", description: "Make the directory" },
			result: { output: "", exit_code: 0, note: mockLegacyAgentNote },
		}),
	},
};

export const CommandInBackground: Story = {
	args: {
		parsedMessages: buildEntries([mockNestedCall(1, { state: "started" })], {
			result: {
				success: true,
				exit_code: 0,
				backgrounded: true,
				background_process_id: "process-1",
				note: "Tool access ended when the bash call returned. The command keeps running, but its `coder tool` calls now fail.",
				job: { process_id: "process-1", shell: "bash" },
			},
		}),
	},
	play: () => {},
};

// A command that is one server tool call returns the result of that tool.
export const ServerToolResult: Story = {
	args: {
		parsedMessages: buildEntries(
			[
				mockNestedCall(1, {
					tool_id: "builtin:list_agents",
					text: '{"agents":[],"has_more":false,"offset":0,"returned":0,"total":0}',
				}),
			],
			{
				args: {
					command: "coder tool list_agents",
					description: "List the child agents",
				},
				result: { agents: [], total: 0 },
			},
		),
	},
	play: CommandExpanded.play,
};

export const ClientToolNamedBash: Story = {
	args: {
		parsedMessages: buildEntries([], {
			args: { script: "echo hi" },
			result: { stdout: "hi" },
		}),
	},
};

const mockQuestionEntries = buildEntries([
	mockNestedCall(1, {
		tool_id: "builtin:ask_user_question",
		input: { questions: MockAsyncQuestionResult.questions },
		text: JSON.stringify({ questions: MockAsyncQuestionResult.questions }),
	}),
]);

// The steps of an ended turn fold, but not a question or a plan.
export const QuestionInFoldedTurn: Story = {
	args: {
		parsedMessages: mockQuestionEntries,
		askUserQuestionState: deriveAskUserQuestionState(
			mockQuestionEntries,
			[],
			[],
		),
		onSendAskUserQuestionResponse: fn(),
	},
	play: () => {},
};

export const Plan: Story = {
	args: {
		parsedMessages: buildEntries([
			mockNestedCall(1, {
				tool_id: "builtin:propose_plan",
				input: { path: "/home/coder/PLAN.md" },
				text: JSON.stringify({ content: "# Plan\n\n1. Add the route." }),
			}),
		]),
		onImplementPlan: fn(),
	},
	play: () => {},
};

const mockWaitCommand = {
	command: "coder tool acp_wait_agent --json '{...}'",
	description: "Wait for the ACP agent",
};
const mockWaitUserResult: Record<string, string> = JSON.parse(
	JSON.stringify(MockACPWaitResult),
);
const mockWaitCall = (options: Parameters<typeof mockNestedCall>[1]) =>
	mockNestedCall(1, {
		tool_id: "builtin:acp_wait_agent",
		input: MockACPSessionArgs,
		text: JSON.stringify({
			session_id: MockACPWaitResult.session_id,
			harness_id: MockACPWaitResult.harness_id,
			status: "idle",
			response: "All affected tests pass.",
		}),
		...options,
	});

export const ACPWaitRunning: Story = {
	args: {
		chatStatus: "running",
		parsedMessages: buildEntries([mockWaitCall({ state: "started" })], {
			args: mockWaitCommand,
			pendingStatus: "running",
			liveParts: [
				{
					tool_name: "acp_wait_agent",
					result_delta: MockACPTranscriptDeltas.slice(0, 3).join(""),
				},
			],
		}),
	},
};

export const ACPWaitCompleted: Story = {
	args: {
		parsedMessages: buildEntries(
			[mockWaitCall({ user_result: mockWaitUserResult })],
			{
				args: mockWaitCommand,
				result: { output: "All affected tests pass.", exit_code: 0 },
			},
		),
	},
};

export const ACPWaitInterrupted: Story = {
	args: {
		parsedMessages: buildEntries(
			[
				mockWaitCall({
					state: "canceled",
					error: { code: "canceled", message: "the turn was interrupted" },
				}),
			],
			{
				args: mockWaitCommand,
				resultPart: {
					tool_name: "acp_wait_agent",
					result: mockWaitUserResult,
				},
			},
		),
	},
};

export const AdvisorThinking: Story = {
	args: {
		chatStatus: "running",
		parsedMessages: buildEntries(
			[
				mockNestedCall(1, {
					tool_id: "builtin:advisor",
					input: { question: "Which index should I add?" },
					state: "started",
				}),
			],
			{
				args: {
					command: "coder tool advisor --question 'Which index should I add?'",
					description: "Ask the advisor about the index",
				},
				pendingStatus: "running",
				liveParts: [
					{
						tool_name: "advisor",
						reasoning_delta:
							"The table is large, and the query filters by chat.",
					},
				],
			},
		),
	},
};

export const ImageResult: Story = {
	args: {
		parsedMessages: buildEntries(
			[
				mockNestedCall(1, {
					tool_id: "builtin:view_image",
					input: { path: "/repo/chart.png" },
					text: "chart.png, 640x480",
					result: {
						notices: [
							"the tool returned image/png media, which scripts do not receive. Run the tool as a whole bash call to see it.",
						],
					},
				}),
			],
			{
				args: {
					command: "coder tool view_image --path /repo/chart.png",
					description: "Look at the chart",
				},
				resultPart: {
					is_media: true,
					result: {
						data: MockPngBase64,
						mime_type: "image/png",
						text: JSON.stringify({
							output: "chart.png, 640x480",
							exit_code: 0,
							wall_duration_ms: 120,
							note: mockLegacyAgentNote,
						}),
					},
				},
			},
		),
	},
};

export const WorkspaceTemplateChoice: Story = {
	args: {
		parsedMessages: buildEntries(
			[
				mockNestedCall(1, {
					tool_id: "builtin:create_workspace",
					input: { name: "api-fix" },
					text: JSON.stringify({
						created: true,
						owner_name: "alice",
						workspace_name: "api-fix",
						template_id: "2c6f1f0e-93a5-4f0e-8f5b-3d9f7a1b2c3d",
						template_name: "go-dev",
						template_source: "project_default",
					}),
				}),
				mockNestedCall(2, {
					tool_id: "builtin:create_workspace",
					input: { name: "image-build" },
					text: JSON.stringify({
						created: true,
						owner_name: "alice",
						workspace_name: "image-build",
						template_id: "7b1d5c9a-0e42-4a6b-9c3f-5e8d2f4a6b7c",
						template_name: "docker",
						template_source: "chosen",
						template_reason: `**The task** builds images. ${"It needs a Docker daemon. ".repeat(20)}`,
					}),
				}),
				mockNestedCall(3, {
					tool_id: "builtin:create_workspace",
					input: { name: "old-result" },
					text: JSON.stringify({
						created: true,
						owner_name: "alice",
						workspace_name: "old-result",
					}),
				}),
			],
			{
				args: {
					command: "./create-workspaces.sh",
					description: "Create the workspaces",
				},
			},
		),
	},
	parameters: { experiments: ["fork-project-templates"] },
	decorators: [withDashboardProvider],
};

export const WorkspaceTemplateChoiceExperimentOff: Story = {
	...WorkspaceTemplateChoice,
	parameters: { experiments: [] },
};
