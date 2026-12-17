import type { Meta, StoryObj } from "@storybook/react-vite";
import { spyOn } from "storybook/test";
import { API } from "#/api/api";
import { organizationWorkspaceReusePolicyKey } from "#/api/queries/forkWorkspaceReuse";
import { MockDefaultOrganization, mockApiError } from "#/testHelpers/entities";
import {
	MockForkWorkspaceReuseMandatedPolicy,
	MockForkWorkspaceReusePolicy,
} from "#/testHelpers/forkWorkspaceReuse";
import { withDashboardProvider } from "#/testHelpers/storybook";
import { ForkWorkspaceReusePolicy } from "./ForkWorkspaceReusePolicy";

const meta = {
	title: "pages/AISettingsPage/CoderAgentsPage/ForkWorkspaceReusePolicy",
	component: ForkWorkspaceReusePolicy,
	decorators: [withDashboardProvider],
	args: { organization: MockDefaultOrganization, canEdit: true },
	parameters: { experiments: ["fork-workspace-reuse"] },
} satisfies Meta<typeof ForkWorkspaceReusePolicy>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Optional: Story = {
	parameters: {
		queries: [
			{
				key: organizationWorkspaceReusePolicyKey(MockDefaultOrganization.id),
				data: MockForkWorkspaceReusePolicy,
			},
		],
	},
};

export const Mandated: Story = {
	parameters: {
		queries: [
			{
				key: organizationWorkspaceReusePolicyKey(MockDefaultOrganization.id),
				data: MockForkWorkspaceReuseMandatedPolicy,
			},
		],
	},
};

export const ReadOnly: Story = {
	args: { canEdit: false },
	parameters: {
		queries: [
			{
				key: organizationWorkspaceReusePolicyKey(MockDefaultOrganization.id),
				data: MockForkWorkspaceReuseMandatedPolicy,
			},
		],
	},
};

export const ExperimentOff: Story = {
	parameters: {
		experiments: [],
		queries: [
			{
				key: organizationWorkspaceReusePolicyKey(MockDefaultOrganization.id),
				data: MockForkWorkspaceReusePolicy,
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
			mockApiError({ message: "Failed to load the workspace reuse policy." }),
		);
	},
};
