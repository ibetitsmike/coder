// This file is fork code: stories for the fork-project-templates
// experiment's project templates dialog.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, spyOn } from "storybook/test";
import { API } from "#/api/api";
import { getTemplatesQueryKey } from "#/api/queries/templates";
import {
	MockChatProject,
	MockTemplate,
	mockApiError,
} from "#/testHelpers/entities";
import { MockChatProjectWithTemplates } from "#/testHelpers/forkChatProjectTemplates";
import { ForkProjectTemplatesDialog } from "./ForkProjectTemplatesDialog";

const queries = (data: (typeof MockTemplate)[]) => [
	{ key: getTemplatesQueryKey({ deprecated: false }), data },
];

const meta: Meta<typeof ForkProjectTemplatesDialog> = {
	title: "pages/AgentsPage/ProjectPage/ForkProjectTemplatesDialog",
	component: ForkProjectTemplatesDialog,
	args: {
		project: MockChatProjectWithTemplates,
		open: true,
		onOpenChange: fn(),
		onCloseAutoFocus: fn(),
	},
	parameters: { queries: queries([MockTemplate]) },
};

export default meta;
type Story = StoryObj<typeof ForkProjectTemplatesDialog>;

export const Editable: Story = {};

export const NoTemplates: Story = {
	args: { project: MockChatProject },
	parameters: { queries: queries([]) },
};

export const ReadOnly: Story = {
	args: {
		project: {
			...MockChatProjectWithTemplates,
			permissions: { ...MockChatProject.permissions, update: false },
		},
	},
};

export const TemplatesLoading: Story = {
	parameters: { queries: [] },
	beforeEach: () => {
		spyOn(API, "getTemplates").mockReturnValue(new Promise(() => {}));
	},
};

export const TemplatesLoadError: Story = {
	parameters: { queries: [] },
	beforeEach: () => {
		spyOn(API, "getTemplates").mockRejectedValue(
			mockApiError({ message: "Failed to list templates." }),
		);
	},
};
