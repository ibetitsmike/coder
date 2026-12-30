import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn } from "storybook/test";
import { ForkSafetyPauseCard } from "./ForkSafetyPauseCard";

const meta: Meta<typeof ForkSafetyPauseCard> = {
	title: "pages/AgentsPage/ForkSafetyPauseCard",
	component: ForkSafetyPauseCard,
	args: {
		message:
			"Paused: the agent repeated the same tool call 30 times with the same result. Send a message to say how to go on.",
		detail: "Tool: bash",
		pausedAt: "2026-01-01T12:00:00",
		continuedBy: "viewer",
		hasWaitingMessages: false,
		isSending: false,
		onContinue: fn(),
	},
};
export default meta;
type Story = StoryObj<typeof ForkSafetyPauseCard>;

export const Owner: Story = {};

/** A chat that was paused before the server stored the name of the tool. */
export const WithoutToolName: Story = { args: { detail: undefined } };

export const WaitingMessages: Story = { args: { hasWaitingMessages: true } };

export const Sending: Story = { args: { isSending: true } };

/** The chat cannot take a turn now, for example during a history edit. */
export const CannotSend: Story = { args: { onContinue: undefined } };

export const AnotherViewer: Story = { args: { continuedBy: "owner" } };

/** An archived chat or a workflow step. The server gives a step no advice. */
export const NobodyCanContinue: Story = {
	args: {
		continuedBy: "nobody",
		message:
			"Paused: the agent repeated the same tool call 30 times with the same result.",
	},
};

export const NarrowScreen: Story = {
	args: { hasWaitingMessages: true },
	decorators: [(Story) => <div className="w-80">{Story()}</div>],
};
