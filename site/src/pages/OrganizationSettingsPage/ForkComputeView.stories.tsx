import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, userEvent, within } from "storybook/test";
import {
	MockComputeDatabase,
	MockComputeWorkspace,
} from "#/testHelpers/forkCompute";
import { ForkComputeView } from "./ForkComputeView";

const meta = {
	title: "pages/OrganizationSettingsPage/Compute",
	component: ForkComputeView,
	args: {
		inventory: {
			can_manage: true,
			instances: [MockComputeDatabase, MockComputeWorkspace],
		},
		pending: false,
		error: null,
		onProbe: fn(),
		onRevoke: fn(),
	},
} satisfies Meta<typeof ForkComputeView>;
export default meta;
type Story = StoryObj<typeof meta>;

export const Inventory: Story = {};
export const ReadOnly: Story = {
	args: {
		inventory: {
			can_manage: false,
			instances: [{ ...MockComputeDatabase, operations: ["database.read"] }],
		},
	},
};
export const Empty: Story = {
	args: { inventory: { can_manage: true, instances: [] } },
};
export const Loading: Story = { args: { inventory: undefined } };
export const ErrorState: Story = {
	args: {
		inventory: undefined,
		error: new Error("Could not load the compute inventory."),
	},
};
export const RefreshFailed: Story = {
	args: { error: new Error("Could not refresh the compute inventory.") },
};
export const Updating: Story = { args: { pending: true } };
export const RevokeBinding: Story = {
	play: async ({ canvasElement }) => {
		await userEvent.click(
			within(canvasElement).getByRole("button", { name: /Revoke/ }),
		);
	},
};
