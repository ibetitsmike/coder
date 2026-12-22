import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn } from "storybook/test";
import { mockApiError } from "#/testHelpers/entities";
import { ForkNestedCallsAlert } from "./ForkNestedCallsAlert";

const meta: Meta<typeof ForkNestedCallsAlert> = {
	title: "pages/AgentsPage/ForkNestedCallsAlert",
	component: ForkNestedCallsAlert,
	args: {
		error: mockApiError({
			message: "Failed to read the nested calls.",
			detail: "The database is not reachable.",
		}),
		isRetrying: false,
		onRetry: fn(),
	},
};
export default meta;
type Story = StoryObj<typeof ForkNestedCallsAlert>;

export const Failed: Story = {};

export const Retrying: Story = { args: { isRetrying: true } };
