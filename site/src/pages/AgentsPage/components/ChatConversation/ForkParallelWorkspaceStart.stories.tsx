import type { Meta, StoryObj } from "@storybook/react-vite";
import { preferenceSettingsKey } from "#/api/queries/users";
import type * as TypesGen from "#/api/typesGenerated";
import { MockChatMessage } from "#/testHelpers/chatEntities";
import { MockUserPreferenceSettings } from "#/testHelpers/entities";
import {
	MockBashStartMessages,
	MockBashTestCallID,
} from "#/testHelpers/forkBashWorkspaceStart";
import { MessageScroller } from "#/vendor/message-scroller";
import { ConversationTimeline } from "./ConversationTimeline";
import { parseMessagesWithMergedTools } from "./messageParsing";
import {
	buildLiveStatus,
	buildStreamRenderState,
	MockEmptyQuestionState,
	pinFixtureClock,
	workingFixtureTime,
} from "./storyFixtures";
import { expandBlock } from "./storyPlay";

// A start_workspace call beside a read_file call in one step, as the stream
// shows it after a reconnect replays the step and once the step is saved.
// The reconnect itself is covered by forkParallelWorkspaceStart.test.tsx,
// and scroll-follow through it by
// AgentChatPage/ForkParallelWorkspaceStartScroll.stories.tsx. In bash the
// server refuses the start and runs the other command, and
// AgentChatPage/forkBashWorkspaceStart.test.tsx covers that. Issue #601.

const startCallID = "call-start-workspace";
const readCallID = "call-read-file";

const userMessage: TypesGen.ChatMessage = {
	...MockChatMessage,
	id: 1,
	created_at: workingFixtureTime(0),
	content: [{ type: "text", text: "Start my workspace and read main.go" }],
};

const meta: Meta<typeof ConversationTimeline> = {
	title: "pages/AgentsPage/ChatConversation/ForkParallelWorkspaceStart",
	component: ConversationTimeline,
	beforeEach: pinFixtureClock,
	parameters: {
		queries: [{ key: preferenceSettingsKey, data: MockUserPreferenceSettings }],
	},
	args: {
		organizationId: "organization-id",
		subagentTitles: new Map(),
		askUserQuestionState: MockEmptyQuestionState,
	},
	decorators: [
		(Story) => (
			<MessageScroller.Provider autoScroll defaultScrollPosition="end">
				<MessageScroller.Root>
					<MessageScroller.Viewport className="max-h-150 overflow-auto">
						<MessageScroller.Content>
							<Story />
						</MessageScroller.Content>
					</MessageScroller.Viewport>
				</MessageScroller.Root>
			</MessageScroller.Provider>
		),
	],
};
export default meta;
type Story = StoryObj<typeof ConversationTimeline>;

export const StartingBesideFinishedRead: Story = {
	args: {
		chatStatus: "running",
		parsedMessages: parseMessagesWithMergedTools([userMessage]),
		...buildStreamRenderState([
			{
				type: "tool-call",
				tool_call_id: startCallID,
				tool_name: "start_workspace",
				args_delta: '{"workspace_',
				created_at: workingFixtureTime(1),
			},
			{
				type: "tool-call",
				tool_call_id: readCallID,
				tool_name: "read_file",
				args_delta: '{"path":"main',
				created_at: workingFixtureTime(1),
			},
			{
				type: "tool-call",
				tool_call_id: startCallID,
				tool_name: "start_workspace",
				args_delta: 'name":"dev"}',
			},
			{
				type: "tool-call",
				tool_call_id: readCallID,
				tool_name: "read_file",
				args_delta: '.go"}',
			},
			{
				type: "tool-result",
				tool_call_id: readCallID,
				tool_name: "read_file",
				result: { content: "package main" },
			},
		]),
	},
};

export const SavedStep: Story = {
	args: {
		chatStatus: "waiting",
		parsedMessages: parseMessagesWithMergedTools([
			userMessage,
			{
				...MockChatMessage,
				id: 2,
				role: "assistant",
				created_at: workingFixtureTime(1),
				content: [
					{
						type: "tool-call",
						tool_call_id: startCallID,
						tool_name: "start_workspace",
						args: { workspace_name: "dev" },
					},
					{
						type: "tool-call",
						tool_call_id: readCallID,
						tool_name: "read_file",
						args: { path: "main.go" },
					},
				],
			},
			{
				...MockChatMessage,
				id: 3,
				role: "tool",
				created_at: workingFixtureTime(9),
				content: [
					{
						type: "tool-result",
						tool_call_id: startCallID,
						tool_name: "start_workspace",
						result: { workspace_name: "dev" },
					},
					{
						type: "tool-result",
						tool_call_id: readCallID,
						tool_name: "read_file",
						result: { content: "package main" },
					},
				],
			},
		]),
		streamState: null,
		streamTools: [],
		liveStatus: buildLiveStatus({ chatStatus: "waiting" }),
	},
	play: expandBlock(/^(Worked|Completed)/),
};

export const BashStartRefusedBesideRunningCommand: Story = {
	args: {
		chatStatus: "running",
		parsedMessages: parseMessagesWithMergedTools(
			MockBashStartMessages.slice(0, 3),
			{ pendingToolCallIDs: new Set([MockBashTestCallID]) },
		),
		streamState: null,
		streamTools: [],
		liveStatus: buildLiveStatus({ chatStatus: "running" }),
	},
};

export const BashStartRefusedSavedStep: Story = {
	args: {
		chatStatus: "waiting",
		parsedMessages: parseMessagesWithMergedTools(MockBashStartMessages),
		streamState: null,
		streamTools: [],
		liveStatus: buildLiveStatus({ chatStatus: "waiting" }),
	},
	play: expandBlock(/^(Worked|Completed)/),
};
