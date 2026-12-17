import type { Meta, StoryObj } from "@storybook/react-vite";
import { expect, within } from "storybook/test";
import { organizationWorkspaceReusePolicyKey } from "#/api/queries/forkWorkspaceReuse";
import { MockDefaultOrganization } from "#/testHelpers/entities";
import { withDashboardProvider } from "#/testHelpers/storybook";
import { ForkWorkspaceReusePolicy } from "./ForkWorkspaceReusePolicy";

const policyQuery = (requireConfirmation: boolean) => [
	{
		key: organizationWorkspaceReusePolicyKey(MockDefaultOrganization.id),
		data: { require_confirmation: requireConfirmation },
	},
];

const meta = {
	title: "pages/AISettingsPage/CoderAgentsPage/ForkWorkspaceReusePolicy",
	component: ForkWorkspaceReusePolicy,
	decorators: [withDashboardProvider],
	args: { organization: MockDefaultOrganization, canEdit: true },
	parameters: {
		experiments: ["fork-workspace-reuse"],
		queries: policyQuery(false),
	},
} satisfies Meta<typeof ForkWorkspaceReusePolicy>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Optional: Story = {};

export const Mandated: Story = {
	parameters: { queries: policyQuery(true) },
};

export const ReadOnly: Story = {
	args: { canEdit: false },
	parameters: { queries: policyQuery(true) },
	play: async ({ canvasElement }) => {
		const toggle = await within(canvasElement).findByRole("switch");
		await expect(toggle).toBeChecked();
		await expect(toggle).toBeDisabled();
	},
};

export const ExperimentOff: Story = {
	parameters: { experiments: [] },
	play: async ({ canvasElement }) => {
		await expect(within(canvasElement).queryByRole("switch")).toBeNull();
	},
};
