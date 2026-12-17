import type { Meta, StoryObj } from "@storybook/react-vite";
import { spyOn } from "storybook/test";
import { API } from "#/api/api";
import { myWorkspaceReuseConfirmationKey } from "#/api/queries/forkWorkspaceReuse";
import {
	MockDefaultOrganization,
	MockOrganization2,
	MockUserOwner,
	mockApiError,
} from "#/testHelpers/entities";
import {
	MockForkWorkspaceReuseConfirmation,
	MockForkWorkspaceReuseMandatedConfirmation,
	MockForkWorkspaceReuseOptedOutConfirmation,
} from "#/testHelpers/forkWorkspaceReuse";
import {
	withAuthProvider,
	withDashboardProvider,
} from "#/testHelpers/storybook";
import { ForkWorkspaceReuseSettings } from "./ForkWorkspaceReuseSettings";

const meta = {
	title: "pages/AgentsPage/ForkWorkspaceReuseSettings",
	component: ForkWorkspaceReuseSettings,
	decorators: [withAuthProvider, withDashboardProvider],
	parameters: {
		experiments: ["fork-workspace-reuse"],
		user: MockUserOwner,
	},
} satisfies Meta<typeof ForkWorkspaceReuseSettings>;

export default meta;
type Story = StoryObj<typeof meta>;

export const AsksByDefault: Story = {
	parameters: {
		queries: [
			{
				key: myWorkspaceReuseConfirmationKey(MockDefaultOrganization.id),
				data: MockForkWorkspaceReuseConfirmation,
			},
		],
	},
};

export const OptedOut: Story = {
	parameters: {
		queries: [
			{
				key: myWorkspaceReuseConfirmationKey(MockDefaultOrganization.id),
				data: MockForkWorkspaceReuseOptedOutConfirmation,
			},
		],
	},
};

export const MandatedByOrganization: Story = {
	parameters: {
		queries: [
			{
				key: myWorkspaceReuseConfirmationKey(MockDefaultOrganization.id),
				data: MockForkWorkspaceReuseMandatedConfirmation,
			},
		],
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
				data: MockForkWorkspaceReuseConfirmation,
			},
			{
				key: myWorkspaceReuseConfirmationKey(MockOrganization2.id),
				data: MockForkWorkspaceReuseMandatedConfirmation,
			},
		],
	},
};

export const ExperimentOff: Story = {
	parameters: {
		experiments: [],
		queries: [
			{
				key: myWorkspaceReuseConfirmationKey(MockDefaultOrganization.id),
				data: MockForkWorkspaceReuseConfirmation,
			},
		],
	},
};

export const Loading: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockReturnValue(new Promise(() => {}));
	},
};

export const LoadError: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockRejectedValue(
			mockApiError({
				message: "Failed to load your workspace reuse preference.",
			}),
		);
	},
};
