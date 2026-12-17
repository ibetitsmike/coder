import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, userEvent, within } from "storybook/test";
import {
	MockComputeApp,
	MockComputeGit,
	MockComputeWorkspace,
} from "#/testHelpers/forkCompute";
import { ForkComputeView } from "./ForkComputeView";

const meta = {
	title: "pages/OrganizationSettingsPage/Compute",
	component: ForkComputeView,
	args: {
		inventory: {
			can_manage: true,
			workspace_count: 1,
			instances: [MockComputeGit, MockComputeWorkspace, MockComputeApp],
		},
		pending: false,
		error: null,
		onProbe: fn(),
		onRevoke: fn(),
	},
} satisfies Meta<typeof ForkComputeView>;
export default meta;
type Story = StoryObj<typeof meta>;

const mockReadOnlyGit = { ...MockComputeGit, operations: ["clone"] };

export const Inventory: Story = {};
export const Mobile: Story = {
	globals: { viewport: { value: "iphone12", isRotated: false } },
	parameters: { pixel: { matrix: { viewports: ["phone"] } } },
};
export const ReadOnly: Story = {
	args: {
		inventory: {
			can_manage: false,
			workspace_count: 0,
			instances: [mockReadOnlyGit],
		},
	},
};
export const Empty: Story = {
	args: { inventory: { can_manage: true, workspace_count: 0, instances: [] } },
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
const mockLongScopeGit = {
	...MockComputeGit,
	bindings: MockComputeGit.bindings.map((binding) => ({
		...binding,
		scope: "orders".padEnd(128, "x"),
	})),
};

export const RevokeBinding: Story = {
	args: {
		inventory: {
			can_manage: true,
			workspace_count: 0,
			instances: [mockLongScopeGit],
		},
	},
	play: async ({ canvasElement }) => {
		await userEvent.click(
			within(canvasElement).getByRole("button", { name: /Revoke/ }),
		);
	},
};
