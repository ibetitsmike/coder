// This file is fork code: fork tools add their renderers here, so an upstream
// sync of Tool.tsx stays clean. Upstream tools are wrapped in Tool.tsx.

import type React from "react";
import type { Experiment } from "#/api/typesGenerated";
import { ForkBashToolRenderer } from "./ForkBashTool";
import { ForkChatTranscriptToolRenderer } from "./ForkChatTranscriptTool";
import {
	ForkListFamilyChatsToolRenderer,
	ForkMessageFamilyChatToolRenderer,
} from "./ForkFamilyMessageTool";
import { ForkNotifyUserToolRenderer } from "./ForkNotifyUserTool";
import { ForkRequestWorkspaceToolRenderer } from "./ForkRequestWorkspaceTool";
import { ForkScheduleWakeupToolRenderer } from "./ForkScheduleWakeupTool";
import { ForkSearchChatsToolRenderer } from "./ForkSearchChatsTool";
import { ForkTodoToolRenderer } from "./ForkTodoTool";
import { ForkWaitForEventsToolRenderer } from "./ForkWaitForEventsTool";
import { ForkWorkflowToolRenderer } from "./ForkWorkflowTool";
import { useForkExperiment } from "./forkToolUtils";
import type { toolRenderers } from "./Tool";

type ToolRendererProps = React.ComponentProps<(typeof toolRenderers)[string]>;

type ToolRenderer = React.FC<ToolRendererProps>;

/** A renderer shows fallback for output it cannot parse. */
export type ForkToolRendererProps = ToolRendererProps & {
	fallback: ToolRenderer;
};

const gate = (
	experiment: Experiment,
	Renderer: React.FC<ForkToolRendererProps>,
	Fallback: ToolRenderer,
): ToolRenderer => {
	const GatedRenderer: ToolRenderer = (props) => {
		if (!useForkExperiment(experiment)) {
			return <Fallback {...props} />;
		}
		return <Renderer {...props} fallback={Fallback} />;
	};
	return GatedRenderer;
};

/**
 * A name must not match an upstream renderer: Tool.tsx spreads these last,
 * so a match would silently replace it. fallback is a parameter, not an
 * import, so this file avoids a runtime import cycle with Tool.tsx.
 */
export const createForkToolRenderers = (
	fallback: ToolRenderer,
): Record<string, ToolRenderer> => {
	const todoRenderer = gate("fork-chat-todos", ForkTodoToolRenderer, fallback);
	const workflowRenderer = gate(
		"fork-workflows",
		ForkWorkflowToolRenderer,
		fallback,
	);
	return {
		bash: (props) => <ForkBashToolRenderer {...props} fallback={fallback} />,
		todo_write: todoRenderer,
		todo_read: todoRenderer,
		search_chats: gate(
			"fork-chat-todos",
			ForkSearchChatsToolRenderer,
			fallback,
		),
		read_chat_transcript: gate(
			"fork-chat-todos",
			ForkChatTranscriptToolRenderer,
			fallback,
		),
		schedule_wakeup: gate(
			"fork-chat-wakeups",
			ForkScheduleWakeupToolRenderer,
			fallback,
		),
		wait_for_events: gate(
			"fork-chat-wakeups",
			ForkWaitForEventsToolRenderer,
			fallback,
		),
		notify_user: gate(
			"fork-chat-wakeups",
			ForkNotifyUserToolRenderer,
			fallback,
		),
		request_workspace: gate(
			"fork-workspace-reuse",
			ForkRequestWorkspaceToolRenderer,
			fallback,
		),
		run_workflow: workflowRenderer,
		await_workflow: workflowRenderer,
		message_family_chat: gate(
			"fork-family-messages",
			ForkMessageFamilyChatToolRenderer,
			fallback,
		),
		list_family_chats: gate(
			"fork-family-messages",
			ForkListFamilyChatsToolRenderer,
			fallback,
		),
	};
};
