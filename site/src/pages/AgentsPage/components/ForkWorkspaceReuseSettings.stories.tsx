import type { Meta, StoryObj } from "@storybook/react-vite";
import { expect, within } from "storybook/test";
import { myWorkspaceReuseConfirmationKey } from "#/api/queries/forkWorkspaceReuse";
import type { ForkMemberWorkspaceReuseConfirmation } from "#/api/typesGenerated";
import {
	MockDefaultOrganization,
	MockOrganization2,
	MockUserOwner,
} from "#/testHelpers/entities";
import {
	withAuthProvider,
	withDashboardProvider,
} from "#/testHelpers/storybook";
import { ForkWorkspaceReuseSettings } from "./ForkWorkspaceReuseSettings";

const confirmation = (
	extra: Partial<ForkMemberWorkspaceReuseConfirmation> = {},
): ForkMemberWorkspaceReuseConfirmation => ({
	skip_requested: false,
	mandated: false,
	require_confirmation: true,
	...extra,
});

const meta = {
	title: "pages/AgentsPage/ForkWorkspaceReuseSettings",
	component: ForkWorkspaceReuseSettings,
	decorators: [withAuthProvider, withDashboardProvider],
	parameters: {
		experiments: ["fork-workspace-reuse"],
		user: MockUserOwner,
		queries: [
			{
				key: myWorkspaceReuseConfirmationKey(MockDefaultOrganization.id),
				data: confirmation(),
			},
		],
	},
} satisfies Meta<typeof ForkWorkspaceReuseSettings>;

export default meta;
type Story = StoryObj<typeof meta>;

export const AsksByDefault: Story = {};

export const OptedOut: Story = {
	parameters: {
		queries: [
			{
				key: myWorkspaceReuseConfirmationKey(MockDefaultOrganization.id),
				data: confirmation({
					skip_requested: true,
					require_confirmation: false,
				}),
			},
		],
	},
};

export const MandatedByOrganization: Story = {
	parameters: {
		queries: [
			{
				key: myWorkspaceReuseConfirmationKey(MockDefaultOrganization.id),
				data: confirmation({ skip_requested: true, mandated: true }),
			},
		],
	},
	play: async ({ canvasElement }) => {
		const toggle = await within(canvasElement).findByRole("switch");
		await expect(toggle).toBeChecked();
		await expect(toggle).toBeDisabled();
	},
};

export const MultipleOrganizations: Story = {
	parameters: {
		user: {
			...MockUserOwner,
			organization_ids: [MockDefaultOrganization.id, MockOrganization2.id],
		},
		organizations: [MockDefaultOrganization, MockOrganization2],
		queries: [
			{
				key: myWorkspaceReuseConfirmationKey(MockDefaultOrganization.id),
				data: confirmation(),
			},
			{
				key: myWorkspaceReuseConfirmationKey(MockOrganization2.id),
				data: confirmation({ mandated: true }),
			},
		],
	},
};

export const ExperimentOff: Story = {
	parameters: { experiments: [] },
	play: async ({ canvasElement }) => {
		await expect(within(canvasElement).queryByRole("switch")).toBeNull();
	},
};
