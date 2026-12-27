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
import {
	MockWorkspaceReuseOff,
	MockWorkspaceReuseOn,
	MockWorkspaceReusePolicyOff,
	MockWorkspaceReusePolicyOn,
} from "#/testHelpers/forkWorkspaceReuse";
import { withDashboardProvider } from "#/testHelpers/storybook";
import {
	ForkWorkspaceReusePolicySettings,
	ForkWorkspaceReuseSettings,
} from "./ForkWorkspaceReuseSettings";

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
	},
	render: () => <ForkWorkspaceReuseSettings />,
};
export default meta;
type Story = StoryObj;

const admin: Story["render"] = () => <ForkWorkspaceReusePolicySettings />;

const select: Story["play"] = async ({ canvasElement }) => {
	await userEvent.click(within(canvasElement).getByRole("switch"));
};

export const Off: Story = {
	parameters: {
		queries: [
			{ key: chatWorkspaceReuseSettingsKey, data: MockWorkspaceReuseOff },
			{ key: chatWorkspaceReusePolicyKey, data: MockWorkspaceReusePolicyOff },
		],
	},
};

export const On: Story = {
	parameters: {
		queries: [
			{ key: chatWorkspaceReuseSettingsKey, data: MockWorkspaceReuseOn },
			{ key: chatWorkspaceReusePolicyKey, data: MockWorkspaceReusePolicyOff },
		],
	},
};

export const RequiredByAdmin: Story = {
	parameters: {
		queries: [
			{ key: chatWorkspaceReuseSettingsKey, data: MockWorkspaceReuseOn },
			{ key: chatWorkspaceReusePolicyKey, data: MockWorkspaceReusePolicyOn },
		],
	},
};

export const VersionedPartsOff: Story = {
	parameters: {
		experiments: ["fork-workspace-reuse"],
		queries: [
			{ key: chatWorkspaceReuseSettingsKey, data: MockWorkspaceReuseOn },
			{ key: chatWorkspaceReusePolicyKey, data: MockWorkspaceReusePolicyOff },
		],
	},
};

export const Loading: Story = {
	parameters: {
		queries: [],
	},
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockReturnValue(new Promise(() => {}));
	},
};

export const LoadError: Story = {
	parameters: {
		queries: [],
	},
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockRejectedValue(
			mockApiQueryError({ message: "Failed to read the setting." }),
		);
	},
};

export const RefreshError: Story = {
	parameters: {
		queries: [
			{ key: chatWorkspaceReuseSettingsKey, data: MockWorkspaceReuseOn },
			{ key: chatWorkspaceReusePolicyKey, data: MockWorkspaceReusePolicyOff },
		],
	},
	beforeEach: LoadError.beforeEach,
	play: async () => {
		await capturedQueryClient?.refetchQueries();
	},
};

export const Saving: Story = {
	parameters: {
		queries: [
			{ key: chatWorkspaceReuseSettingsKey, data: MockWorkspaceReuseOff },
			{ key: chatWorkspaceReusePolicyKey, data: MockWorkspaceReusePolicyOff },
		],
	},
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "put").mockReturnValue(new Promise(() => {}));
	},
	play: select,
};

export const SaveError: Story = {
	parameters: {
		queries: [
			{ key: chatWorkspaceReuseSettingsKey, data: MockWorkspaceReuseOff },
			{ key: chatWorkspaceReusePolicyKey, data: MockWorkspaceReusePolicyOff },
		],
	},
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "put").mockRejectedValue(
			mockApiQueryError({ message: "Failed to update the setting." }),
		);
	},
	play: select,
};

export const AdminOff: Story = {
	parameters: {
		queries: [
			{ key: chatWorkspaceReusePolicyKey, data: MockWorkspaceReusePolicyOff },
		],
	},
	render: admin,
};

export const AdminOn: Story = {
	parameters: {
		queries: [
			{ key: chatWorkspaceReusePolicyKey, data: MockWorkspaceReusePolicyOn },
		],
	},
	render: admin,
};

export const AdminLoading: Story = {
	parameters: {
		queries: [],
	},
	beforeEach: Loading.beforeEach,
	render: admin,
};

export const AdminLoadError: Story = {
	parameters: {
		queries: [],
	},
	beforeEach: LoadError.beforeEach,
	render: admin,
};

export const AdminRefreshError: Story = {
	parameters: {
		queries: [
			{ key: chatWorkspaceReusePolicyKey, data: MockWorkspaceReusePolicyOff },
		],
	},
	beforeEach: LoadError.beforeEach,
	play: RefreshError.play,
	render: admin,
};

export const AdminSaving: Story = {
	parameters: {
		queries: [
			{ key: chatWorkspaceReusePolicyKey, data: MockWorkspaceReusePolicyOff },
		],
	},
	beforeEach: Saving.beforeEach,
	play: select,
	render: admin,
};

export const AdminSaveError: Story = {
	parameters: {
		queries: [
			{ key: chatWorkspaceReusePolicyKey, data: MockWorkspaceReusePolicyOff },
		],
	},
	beforeEach: SaveError.beforeEach,
	play: select,
	render: admin,
};
