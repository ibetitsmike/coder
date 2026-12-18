import type { Meta, StoryObj } from "@storybook/react-vite";
import { useState } from "react";
import { fn, userEvent, within } from "storybook/test";
import { OrganizationSettingsContext } from "#/modules/management/OrganizationSettingsLayout";
import { mockApiError } from "#/testHelpers/entities";
import {
	MockComputeApp,
	MockComputeGit,
	MockComputeWorkspace,
} from "#/testHelpers/forkCompute";
import { withDashboardProvider } from "#/testHelpers/storybook";
import ForkComputePage from "./ForkComputePage";
import { ForkComputeView } from "./ForkComputeView";

const meta = {
	title: "pages/OrganizationSettingsPage/Compute",
	component: ForkComputeView,
	args: {
		inventory: {
			can_manage: true,
			workspace_count: 1,
			instances: [MockComputeGit, MockComputeApp, MockComputeWorkspace],
		},
		page: 1,
		onPageChange: fn(),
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
export const MissingOrganization: Story = {
	decorators: [withDashboardProvider],
	parameters: { experiments: ["fork-compute"] },
	render: () => (
		<OrganizationSettingsContext.Provider
			value={{ organizations: [], organizationPermissionsByOrganizationId: {} }}
		>
			<ForkComputePage />
		</OrganizationSettingsContext.Provider>
	),
};
export const AccessDenied: Story = {
	args: {
		inventory: undefined,
		error: mockApiError({ status: 403, message: "Forbidden" }),
	},
};
const mockUnavailableGit = {
	...MockComputeGit,
	type: "unknown",
	health: "unknown",
	operator: "",
	limits: "",
	operations: [],
};
export const UnavailableAdapter: Story = {
	args: {
		inventory: {
			can_manage: true,
			workspace_count: 0,
			instances: [mockUnavailableGit],
		},
	},
};
export const RefreshFailed: Story = {
	args: { error: new Error("Could not refresh the compute inventory.") },
};
export const Updating: Story = {
	args: { pending: true },
	play: async () => {
		await userEvent.tab();
	},
};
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

export const StaleRevoke: Story = {
	render: function FailedRefresh(args) {
		const [error, setError] = useState<Error>();
		return (
			<div
				onClickCapture={() =>
					setError(new Error("Could not refresh the compute inventory."))
				}
			>
				<ForkComputeView {...args} error={error} />
			</div>
		);
	},
	play: RevokeBinding.play,
};

export const WorkspacePage: Story = {
	args: {
		page: 2,
		inventory: {
			can_manage: true,
			workspace_count: 51,
			instances: [MockComputeWorkspace],
		},
	},
};

export const EmptiedWorkspacePage: Story = {
	args: {
		page: 2,
		inventory: { can_manage: true, workspace_count: 50, instances: [] },
	},
};
