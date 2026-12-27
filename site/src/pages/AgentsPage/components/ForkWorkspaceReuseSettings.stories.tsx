// This file is fork code: stories for the two switches of the
// fork-workspace-reuse experiment.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { type QueryClient, useQueryClient } from "react-query";
import { spyOn, userEvent, within } from "storybook/test";
import { API } from "#/api/api";
import {
	chatWorkspaceReusePolicyKey,
	chatWorkspaceReuseSettingsKey,
} from "#/api/queries/forkWorkspaceReuse";
import { mockApiQueryError } from "#/testHelpers/entities";
import { withDashboardProvider } from "#/testHelpers/storybook";
import {
	ForkWorkspaceReusePolicySettings,
	ForkWorkspaceReuseSettings,
} from "./ForkWorkspaceReuseSettings";

const seed = (skip: boolean, require: boolean) => [
	{ key: chatWorkspaceReuseSettingsKey, data: { skip_confirmation: skip } },
	{ key: chatWorkspaceReusePolicyKey, data: { require_confirmation: require } },
];

let capturedQueryClient: QueryClient | undefined;

const meta: Meta = {
	title: "pages/AgentsPage/ForkWorkspaceReuseSettings",
	decorators: [
		(Story) => {
			capturedQueryClient = useQueryClient();
			return <Story />;
		},
		withDashboardProvider,
	],
	parameters: {
		experiments: ["fork-workspace-reuse", "fork-versioned-parts"],
		queries: seed(false, false),
	},
	render: () => <ForkWorkspaceReuseSettings />,
};
export default meta;
type Story = StoryObj;

const admin: Story["render"] = () => <ForkWorkspaceReusePolicySettings />;

const select: Story["play"] = async ({ canvasElement }) => {
	await userEvent.click(within(canvasElement).getByRole("switch"));
};

export const Off: Story = {};

export const On: Story = { parameters: { queries: seed(true, false) } };

export const RequiredByAdmin: Story = {
	parameters: { queries: seed(true, true) },
};

export const VersionedPartsOff: Story = {
	parameters: {
		experiments: ["fork-workspace-reuse"],
		queries: seed(true, false),
	},
};

export const Loading: Story = {
	parameters: { queries: [] },
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockReturnValue(new Promise(() => {}));
	},
};

export const LoadError: Story = {
	parameters: { queries: [] },
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockRejectedValue(
			mockApiQueryError({ message: "Failed to read the setting." }),
		);
	},
};

export const RefreshError: Story = {
	parameters: { queries: seed(true, false) },
	beforeEach: LoadError.beforeEach,
	play: async () => {
		await capturedQueryClient?.refetchQueries();
	},
};

export const Saving: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "put").mockReturnValue(new Promise(() => {}));
	},
	play: select,
};

export const SaveError: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "put").mockRejectedValue(
			mockApiQueryError({ message: "Failed to update the setting." }),
		);
	},
	play: select,
};

export const AdminOff: Story = { render: admin };

export const AdminOn: Story = {
	parameters: { queries: seed(false, true) },
	render: admin,
};

export const AdminLoading: Story = { ...Loading, render: admin };

export const AdminLoadError: Story = { ...LoadError, render: admin };

export const AdminRefreshError: Story = { ...RefreshError, render: admin };

export const AdminSaving: Story = { ...Saving, render: admin };

export const AdminSaveError: Story = { ...SaveError, render: admin };
