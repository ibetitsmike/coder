import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn } from "storybook/test";
import { ForkNestedCallsAlert } from "./ForkNestedCallsAlert";

const meta: Meta<typeof ForkNestedCallsAlert> = {
	title: "pages/AgentsPage/ForkNestedCallsAlert",
	component: ForkNestedCallsAlert,
	args: { isRetrying: false, onRetry: fn() },
};
export default meta;
type Story = StoryObj<typeof ForkNestedCallsAlert>;

export const Failed: Story = {};

export const Retrying: Story = { args: { isRetrying: true } };
