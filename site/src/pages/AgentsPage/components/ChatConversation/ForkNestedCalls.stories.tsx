import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, userEvent, within } from "storybook/test";
import { defaultUrlTransform } from "streamdown";
import { preferenceSettingsKey } from "#/api/queries/users";
import type * as TypesGen from "#/api/typesGenerated";
import { MockMCPServerConfig } from "#/testHelpers/chatEntities";
import {
	MockBashMessages,
	mockNestedCall,
} from "#/testHelpers/forkNestedCalls";
import { MessageScroller } from "#/vendor/message-scroller";
import { deriveAskUserQuestionState } from "./askUserQuestionState";
import { ConversationTimeline } from "./ConversationTimeline";
import { forkAttachNestedTools, getNestedToolsByCall } from "./forkNestedTools";
import { parseMessagesWithMergedTools } from "./messageParsing";
import {
	buildLiveStatus,
	MockAsyncQuestionResult,
	MockCollapsedStepsPreferences,
	MockEmptyQuestionState,
	pinFixtureClock,
} from "./storyFixtures";

type BashCallOptions = {
	args?: Record<string, string>;
	result?: Record<string, unknown>;
	isError?: boolean;
	/** The status of a chat whose command has no result yet. */
	pendingStatus?: "running" | "requires_action";
	isWatchPaused?: boolean;
};

const buildEntries = (
	calls: readonly TypesGen.ChatNestedCall[],
	{ args, result, isError, pendingStatus, isWatchPaused }: BashCallOptions = {},
) => {
	const messages = MockBashMessages.slice(0, pendingStatus ? 2 : 3).map(
		(message): TypesGen.ChatMessage => ({
			...message,
			content: message.content?.map((part) => {
				if (part.type === "tool-call" && args) {
					return { ...part, args };
				}
				return part.type === "tool-result" && (result || isError)
					? { ...part, result: result ?? part.result, is_error: isError }
					: part;
			}),
		}),
	);
	return forkAttachNestedTools(
		parseMessagesWithMergedTools(messages, {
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

const meta: Meta<typeof ConversationTimeline> = {
	title: "pages/AgentsPage/ChatConversation/ForkNestedCalls",
	component: ConversationTimeline,
	beforeEach: pinFixtureClock,
	parameters: {
		queries: [
			{
				key: preferenceSettingsKey,
				data: {
					...MockCollapsedStepsPreferences,
					collapse_assistant_steps: false,
				},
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

export const MixedMobile: Story = {
	parameters: {
		viewport: { defaultViewport: "mobile1" },
		pixel: { matrix: { viewports: ["phone"] } },
	},
};

// The failed call stays visible.
export const Collapsed: Story = {
	play: async ({ canvasElement }) => {
		await userEvent.click(
			within(canvasElement).getByRole("button", { name: "6 tool calls" }),
		);
	},
};

export const CommandExpanded: Story = {
	play: async ({ canvasElement }) => {
		await userEvent.click(
			within(canvasElement).getByRole("button", { name: "Expand command" }),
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
	play: async ({ canvasElement }) => {
		await userEvent.click(
			within(canvasElement).getByRole("button", {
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

export const CommandInBackground: Story = {
	args: {
		parsedMessages: buildEntries([mockNestedCall(1, { state: "started" })], {
			result: {
				success: true,
				backgrounded: true,
				background_process_id: "process-1",
			},
		}),
	},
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
	parameters: {
		queries: [
			{ key: preferenceSettingsKey, data: MockCollapsedStepsPreferences },
		],
	},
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
};
