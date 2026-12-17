import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn } from "storybook/test";
import {
	MockInlineComments,
	MockInlineCommentWithNote,
} from "#/testHelpers/forkVersionedParts";
import { DEFAULT_AGENT_CHAT_SEND_SHORTCUT } from "../../utils/agentChatSendShortcut";
import { getEditableContentPayload } from "../ChatConversation/messageParsing";
import { ChatMessageInput } from "./ChatMessageInput";

const draft = getEditableContentPayload(
	[
		...(MockInlineComments.content ?? []),
		...(MockInlineCommentWithNote.content?.slice(1) ?? []),
	],
	{ forkInlineComments: true },
);

const meta: Meta<typeof ChatMessageInput> = {
	title: "components/ChatMessageInput/ForkInlineCommentNode",
	component: ChatMessageInput,
	args: {
		"aria-label": "Chat message input",
		placeholder: "Message the agent",
		initialValue: draft.text,
		initialEditorState: draft.editorState,
		sendShortcut: DEFAULT_AGENT_CHAT_SEND_SHORTCUT,
		disabled: false,
		hasWorkspace: false,
		onChange: fn(),
		onEnter: fn(),
	},
	decorators: [
		(Story) => (
			<div className="w-130 rounded-md border p-4">
				<Story />
			</div>
		),
	],
};

export default meta;
type Story = StoryObj<typeof ChatMessageInput>;

/** Three comments, two on the same span, ahead of a note of the user's own. */
export const CommentChips: Story = {};

export const Disabled: Story = {
	args: { disabled: true },
};
