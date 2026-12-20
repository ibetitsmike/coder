import type { Decorator, Meta, StoryObj } from "@storybook/react-vite";
import { fn } from "storybook/test";
import { defaultUrlTransform } from "streamdown";
import type { ChatMessage } from "#/api/typesGenerated";
import { MockFamilyMessage } from "#/testHelpers/forkFamilyMessages";
import {
	MockAgentFamilyMessage,
	MockAgentOriginAnswer,
	MockAttachmentBeforeAnswer,
	MockAutomationWithEvent,
	MockDeclinedAnswer,
	MockEnvelopeLookalike,
	MockInlineComment,
	MockInlineCommentSource,
	MockInlineComments,
	MockInlineCommentWithNote,
	MockLegacyAnswer,
	MockMismatchedAnswer,
	MockMixedOriginAnswer,
	MockPlainAnswer,
	MockSecretAnswer,
	MockTextBeforeAnswer,
	MockTwoVersionedParts,
	MockUnknownOriginAnswer,
	MockUnknownVersionAnswer,
	MockUserAgentEnvelope,
} from "#/testHelpers/forkVersionedParts";
import { withDashboardProvider } from "#/testHelpers/storybook";
import { ForkInlineCommentSourcesProvider } from "./ForkInlineCommentSources";
import { deriveMessageDisplayState } from "./messageHelpers";
import { parseMessageContent } from "./messageParsing";
import { UserMessageContent } from "./UserMessageContent";

const messageArgs = (message: ChatMessage) => {
	const parsed = parseMessageContent(message.content);
	return {
		displayState: deriveMessageDisplayState({
			message,
			parsed,
			hideActions: false,
			hasActiveStream: false,
			isAwaitingFirstStreamChunk: false,
		}),
		markdown: parsed.markdown,
	};
};

const meta: Meta<typeof UserMessageContent> = {
	title: "pages/AgentsPage/ChatConversation/ForkFamilyMessageHeader",
	component: UserMessageContent,
	decorators: [withDashboardProvider],
	parameters: { experiments: ["fork-versioned-parts", "fork-family-messages"] },
	args: {
		...messageArgs(MockFamilyMessage),
		isEditing: false,
		onImageClick: fn(),
		onTextFileClick: fn(),
		urlTransform: defaultUrlTransform,
	},
};

export default meta;
type Story = StoryObj<typeof UserMessageContent>;

export const FamilyMessage: Story = {};

export const ExperimentOff: Story = {
	parameters: { experiments: [] },
};

/** A row without origins still reads as an answer. */
export const LegacyAnswer: Story = {
	args: messageArgs(MockLegacyAnswer),
};

/** Answer text that an agent wrote shows as plain text. */
export const AgentOriginAnswer: Story = {
	args: messageArgs(MockAgentOriginAnswer),
};

/** The origin label is part of the experiment. */
export const AgentOriginVersionedPartsOff: Story = {
	args: messageArgs(MockAgentOriginAnswer),
	parameters: { experiments: ["fork-family-messages"] },
};

/** An origin this client does not know counts as external. */
export const UnknownOriginAnswer: Story = {
	args: messageArgs(MockUnknownOriginAnswer),
};

/** One external part keeps the whole message from reading as an answer. */
export const MixedOriginAnswer: Story = {
	args: messageArgs(MockMixedOriginAnswer),
};

/** Event data never reads as the automation's own prompt. */
export const MixedAutomationEvent: Story = {
	args: messageArgs(MockAutomationWithEvent),
};

/** A user who types an envelope gets their text back, not a header. */
export const EnvelopeLookalike: Story = {
	args: messageArgs(MockEnvelopeLookalike),
};

export const AgentFamilyMessage: Story = {
	args: messageArgs(MockAgentFamilyMessage),
};

/** Envelope text the user started is no family message, even with agent text. */
export const MixedEnvelope: Story = {
	args: messageArgs(MockUserAgentEnvelope),
};

/** An answer renders its payload body, not the text the model reads. */
export const PlainAnswer: Story = {
	args: messageArgs(MockPlainAnswer),
};

/** A secret answer never shows the stored report. */
export const SecretAnswer: Story = {
	args: messageArgs(MockSecretAnswer),
};

export const DeclinedAnswer: Story = {
	args: messageArgs(MockDeclinedAnswer),
};

export const InlineComment: Story = {
	args: messageArgs(MockInlineComment),
};

/** Several comments render in the order sent, each after its quote. */
export const InlineComments: Story = {
	args: messageArgs(MockInlineComments),
};

/** Gives a comment the timeline's sources, with the quoted reply loaded. */
const withInlineCommentSources: Decorator = (Story) => (
	<ForkInlineCommentSourcesProvider
		entries={[{ message: MockInlineCommentSource }]}
		scrollToMessage={fn(() => true)}
	>
		<Story />
	</ForkInlineCommentSourcesProvider>
);

/**
 * In a timeline, a comment whose reply is loaded offers a jump. The third
 * quotes a reply that is not loaded, so it offers none.
 */
export const InlineCommentsWithSource: Story = {
	args: messageArgs(MockInlineComments),
	decorators: [withInlineCommentSources],
};

/** Text after the comments renders as the message body. */
export const InlineCommentWithNote: Story = {
	args: messageArgs(MockInlineCommentWithNote),
};

/**
 * With the experiment off, comments render from their text, and a timeline
 * with the quoted reply loaded offers no jump.
 */
export const InlineCommentsOff: Story = {
	args: messageArgs(MockInlineComments),
	parameters: { experiments: ["fork-family-messages"] },
	decorators: [withInlineCommentSources],
};

/** With the experiment off, an answer renders from its text. */
export const VersionedPartsOff: Story = {
	args: messageArgs(MockPlainAnswer),
	parameters: { experiments: ["fork-family-messages"] },
};

/** A version this client does not know renders from its text. */
export const UnknownVersion: Story = {
	args: messageArgs(MockUnknownVersionAnswer),
};

/** A block that is not the part's text renders from its text. */
export const Mismatched: Story = {
	args: messageArgs(MockMismatchedAnswer),
};

/** An attachment before the answer does not stop its payload rendering. */
export const AttachmentBeforeAnswer: Story = {
	args: messageArgs(MockAttachmentBeforeAnswer),
};

/** Text before an answer joins its block, so both render from their text. */
export const TextBeforeAnswer: Story = {
	args: messageArgs(MockTextBeforeAnswer),
};

/** Two versioned parts join one block, so each renders once from its text. */
export const TwoVersionedParts: Story = {
	args: messageArgs(MockTwoVersionedParts),
};
