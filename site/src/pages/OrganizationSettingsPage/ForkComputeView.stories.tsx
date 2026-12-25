import type { Meta, StoryObj } from "@storybook/react-vite";
import { useState } from "react";
import { fn, screen, spyOn, userEvent, within } from "storybook/test";
import { API } from "#/api/api";
import { OrganizationSettingsContext } from "#/modules/management/OrganizationSettingsLayout";
import {
	MockOrganization,
	MockOrganizationMember,
	MockOrganizationMember2,
	mockApiError,
} from "#/testHelpers/entities";
import {
	MockComputeGit,
	MockComputeInventory,
	MockComputeProfile,
	MockComputeWorkspace,
	MockDisconnectedComputeInventory,
} from "#/testHelpers/forkCompute";
import { withDashboardProvider } from "#/testHelpers/storybook";
import ForkComputePage from "./ForkComputePage";
import { ForkComputeView } from "./ForkComputeView";

const mockConsumer = {
	...MockOrganizationMember,
	user_id: MockComputeGit.bindings[0].consumer,
};

const meta = {
	title: "pages/OrganizationSettingsPage/Compute",
	component: ForkComputeView,
	args: {
		organizationId: MockOrganization.id,
		inventory: MockComputeInventory,
		members: [mockConsumer, MockOrganizationMember2],
		membersError: undefined,
		onRetryMembers: fn(),
		page: 1,
		onPageChange: fn(),
		pending: false,
		error: null,
		onProbe: fn(),
		onRevoke: fn(),
		onDisconnect: fn(),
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
			...MockComputeInventory,
			can_manage: false,
			profiles: [],
			types: [],
			workspace_count: 0,
			instances: [mockReadOnlyGit],
		},
	},
};
const mockEmptyInventory = {
	...MockComputeInventory,
	workspace_count: 0,
	instances: [],
	profiles: [],
};
export const Empty: Story = { args: { inventory: mockEmptyInventory } };
export const InactiveAccess: Story = {
	args: {
		inventory: {
			...MockComputeInventory,
			workspace_count: 0,
			instances: [
				{
					...MockComputeGit,
					bindings: (
						["active", "expired", "membership_changed", "turn_ended"] as const
					).map((status) => ({
						...MockComputeGit.bindings[0],
						id: status,
						status,
					})),
				},
			],
		},
	},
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
			...MockComputeInventory,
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

const openDialog =
	(name: string | RegExp): Story["play"] =>
	async ({ canvasElement }) => {
		await userEvent.click(within(canvasElement).getByRole("button", { name }));
	};

export const RevokeBinding: Story = {
	args: {
		inventory: {
			...MockComputeInventory,
			workspace_count: 0,
			instances: [mockLongScopeGit],
		},
	},
	play: openDialog(/Revoke/),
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
			...MockComputeInventory,
			workspace_count: 51,
			instances: [MockComputeWorkspace],
		},
	},
};

export const EmptiedWorkspacePage: Story = {
	args: {
		page: 2,
		inventory: {
			...MockComputeInventory,
			workspace_count: 50,
			instances: [],
		},
	},
};

export const ApproveProfile: Story = {
	play: openDialog("Approve profile"),
};

export const ConnectResource: Story = {
	play: openDialog("Connect resource"),
};

export const ConnectWithoutProfiles: Story = {
	args: { inventory: mockEmptyInventory },
	play: openDialog("Connect resource"),
};

export const GrantAccess: Story = {
	play: openDialog("Grant access to engineering"),
};

export const DisconnectResource: Story = {
	play: openDialog("Disconnect engineering"),
};

export const Reconnect: Story = {
	args: {
		inventory: {
			...MockDisconnectedComputeInventory,
			profiles: [MockComputeProfile, { ...MockComputeProfile, version: 4 }],
		},
	},
	play: openDialog("Reconnect engineering"),
};

export const ReconnectWithoutHigherVersion: Story = {
	args: { inventory: MockDisconnectedComputeInventory },
	play: openDialog("Reconnect engineering"),
};

const openMemberPicker: Story["play"] = async (context) => {
	await openDialog("Grant access to engineering")?.(context);
	await userEvent.click(await screen.findByRole("button", { name: /^Member/ }));
};

export const ActiveMembers: Story = {
	args: {
		members: [mockConsumer, { ...MockOrganizationMember2, status: "dormant" }],
	},
	play: openMemberPicker,
};

export const LoadingMembers: Story = {
	args: { members: undefined },
	play: openMemberPicker,
};

export const MembersFailed: Story = {
	args: {
		members: undefined,
		membersError: mockApiError({ message: "Could not reach the database." }),
	},
	play: openDialog("Grant access to engineering"),
};

const submitProfile =
	(version: string, settings?: string): Story["play"] =>
	async (context) => {
		await openDialog("Approve profile")?.(context);
		const dialog = within(await screen.findByRole("dialog"));
		await userEvent.type(dialog.getByLabelText(/Name/), "regional");
		await userEvent.clear(dialog.getByLabelText(/Version/));
		await userEvent.type(dialog.getByLabelText(/Version/), version);
		await userEvent.type(dialog.getByLabelText(/Operator/), "platform");
		if (settings) {
			await userEvent.clear(dialog.getByLabelText(/Settings/));
			await userEvent.type(dialog.getByLabelText(/Settings/), settings);
		}
		await userEvent.click(dialog.getByRole("button", { name: "Approve" }));
	};

export const InvalidProfile: Story = {
	play: submitProfile("3", "not JSON"),
};

export const ApprovingProfile: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "post").mockReturnValue(
			new Promise(() => {}),
		);
	},
	play: submitProfile("4"),
};

export const RejectedProfile: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "post").mockRejectedValue(
			mockApiError({ status: 400, message: "" }),
		);
	},
	play: submitProfile("4"),
};
