import type { Meta, StoryObj } from "@storybook/react-vite";
import { expect, fn, within } from "storybook/test";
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
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await expect(canvas.getByText("From an agent")).toBeVisible();
		await expect(canvas.queryByText("Answer")).toBeNull();
	},
};

/** The origin label is part of the experiment. */
export const AgentOriginVersionedPartsOff: Story = {
	args: messageArgs(MockAgentOriginAnswer),
	parameters: { experiments: ["fork-family-messages"] },
	play: async ({ canvasElement }) => {
		await expect(within(canvasElement).queryByText("From an agent")).toBeNull();
	},
};

/** An origin this client does not know counts as external. */
export const UnknownOriginAnswer: Story = {
	args: messageArgs(MockUnknownOriginAnswer),
};

/** One external part keeps the whole message from reading as an answer. */
export const MixedOriginAnswer: Story = {
	args: messageArgs(MockMixedOriginAnswer),
	play: async ({ canvasElement }) => {
		await expect(
			within(canvasElement).getByText("From you and an integration"),
		).toBeVisible();
	},
};

/** Event data never reads as the automation's own prompt. */
export const MixedAutomationEvent: Story = {
	args: messageArgs(MockAutomationWithEvent),
	play: async ({ canvasElement }) => {
		await expect(
			within(canvasElement).getByText("From an automation and an integration"),
		).toBeVisible();
	},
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
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await expect(canvas.getByText("From you and an agent")).toBeVisible();
		await expect(
			canvas.queryByRole("link", { name: "Review the API" }),
		).toBeNull();
	},
};

/** An answer renders its payload body, not the text the model reads. */
export const PlainAnswer: Story = {
	args: messageArgs(MockPlainAnswer),
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await expect(canvas.getByText("Use the payload body.")).toBeVisible();
		await expect(canvas.queryByText(/Use the text body/)).toBeNull();
	},
};

/** A secret answer never shows the stored report. */
export const SecretAnswer: Story = {
	args: messageArgs(MockSecretAnswer),
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await expect(
			canvas.getByText(
				"Secret answer given. The value is stored outside the chat.",
			),
		).toBeVisible();
		await expect(canvas.queryByText(/secret report/)).toBeNull();
	},
};

export const DeclinedAnswer: Story = {
	args: messageArgs(MockDeclinedAnswer),
	play: async ({ canvasElement }) => {
		await expect(
			within(canvasElement).getByText("Declined to answer."),
		).toBeVisible();
	},
};

export const InlineComment: Story = {
	args: messageArgs(MockInlineComment),
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await expect(canvas.getByText("Comment on a quote")).toBeVisible();
		await expect(canvas.getByText("Use staging.")).toBeVisible();
		await expect(canvas.getByText("Why not prod?")).toBeVisible();
		await expect(canvas.queryByText(/Comment on message/)).toBeNull();
	},
};

/** With the experiment off, an answer renders from its text. */
export const VersionedPartsOff: Story = {
	args: messageArgs(MockPlainAnswer),
	parameters: { experiments: ["fork-family-messages"] },
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await expect(canvas.getByText(/Use the text body/)).toBeVisible();
		await expect(canvas.queryByText("Use the payload body.")).toBeNull();
	},
};

/** A version this client does not know renders from its text. */
export const UnknownVersion: Story = {
	args: messageArgs(MockUnknownVersionAnswer),
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await expect(canvas.getByText(/Use the text body/)).toBeVisible();
		await expect(canvas.queryByText("Use the payload body.")).toBeNull();
	},
};

/** A block that is not the part's text renders from its text. */
export const Mismatched: Story = {
	args: messageArgs(MockMismatchedAnswer),
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await expect(canvas.getByText(/Use the text body/)).toBeVisible();
		await expect(canvas.queryByText("Use the payload body.")).toBeNull();
	},
};

/** An attachment before the answer does not stop its payload rendering. */
export const AttachmentBeforeAnswer: Story = {
	args: messageArgs(MockAttachmentBeforeAnswer),
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await expect(canvas.getByText("Use the payload body.")).toBeVisible();
		await expect(canvas.queryByText(/Use the text body/)).toBeNull();
	},
};

/** Text before an answer joins its block, so both render from their text. */
export const TextBeforeAnswer: Story = {
	args: messageArgs(MockTextBeforeAnswer),
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await expect(canvas.getByText(/A note first\./)).toBeVisible();
		await expect(canvas.getAllByText(/Use the text body/)).toHaveLength(1);
		await expect(canvas.queryByText("Use the payload body.")).toBeNull();
	},
};

/** Two versioned parts join one block, so each renders once from its text. */
export const TwoVersionedParts: Story = {
	args: messageArgs(MockTwoVersionedParts),
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await expect(canvas.getAllByText(/Use the text body/)).toHaveLength(1);
		await expect(canvas.getAllByText(/Why not prod\?/)).toHaveLength(1);
		await expect(canvas.queryByText("Use the payload body.")).toBeNull();
		await expect(canvas.queryByText("Comment on a quote")).toBeNull();
	},
};
