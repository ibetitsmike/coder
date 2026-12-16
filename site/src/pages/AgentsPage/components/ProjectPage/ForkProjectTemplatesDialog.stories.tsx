// This file is fork code: stories for the fork-project-templates
// experiment's project templates dialog.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, screen, spyOn, userEvent } from "storybook/test";
import { API } from "#/api/api";
import { getTemplatesQueryKey } from "#/api/queries/templates";
import {
	MockChatProject,
	MockChatProjectTemplate,
	MockChatProjectWithTemplates,
	MockTemplate,
	mockApiError,
} from "#/testHelpers/entities";
import { ForkProjectTemplatesDialog } from "./ForkProjectTemplatesDialog";

const meta: Meta<typeof ForkProjectTemplatesDialog> = {
	title: "pages/AgentsPage/ProjectPage/ForkProjectTemplatesDialog",
	component: ForkProjectTemplatesDialog,
	args: {
		project: MockChatProjectWithTemplates,
		open: true,
		onOpenChange: fn(),
		onCloseAutoFocus: fn(),
	},
	parameters: {
		queries: [
			{
				key: getTemplatesQueryKey({ deprecated: false }),
				data: [MockTemplate],
			},
		],
	},
};

export default meta;
type Story = StoryObj<typeof ForkProjectTemplatesDialog>;

export const Editable: Story = {};

export const NoTemplates: Story = {
	args: { project: MockChatProject },
};

export const ReadOnly: Story = {
	args: {
		project: {
			...MockChatProjectWithTemplates,
			permissions: { ...MockChatProject.permissions, update: false },
		},
	},
};

export const AttachOptions: Story = {
	parameters: {
		queries: [
			{
				key: getTemplatesQueryKey({ deprecated: false }),
				data: [
					MockTemplate,
					{
						...MockTemplate,
						id: "deprecated",
						display_name: "Deprecated",
						deprecated: true,
					},
					{
						...MockTemplate,
						id: "no-agents",
						display_name: "No agents",
						agents_allowed: false,
					},
					{
						...MockTemplate,
						id: "other-org",
						display_name: "Other organization",
						organization_id: "other",
					},
					{
						...MockTemplate,
						id: MockChatProjectTemplate.id,
						display_name: "Already attached",
					},
				],
			},
		],
	},
	play: async () => {
		await userEvent.click(
			screen.getByRole("combobox", { name: "Attach a template" }),
		);
	},
};

export const AllAttached: Story = {
	parameters: {
		queries: [
			{
				key: getTemplatesQueryKey({ deprecated: false }),
				data: [{ ...MockTemplate, id: MockChatProjectTemplate.id }],
			},
		],
	},
	play: async () => {
		await screen.findByText(
			"Every template you can attach is already attached.",
		);
	},
};

export const UnavailableDefault: Story = {
	args: {
		project: {
			...MockChatProjectWithTemplates,
			default_template: { template_id: "hidden-template" },
		},
	},
	play: async () => {
		await screen.findByText("Unavailable template");
	},
};

export const HiddenDefault: Story = {
	args: {
		project: { ...MockChatProjectWithTemplates, default_template: undefined },
	},
	play: async () => {
		await screen.findByRole("button", { name: "Clear default" });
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
	play: async () => {
		// The list query retries this error three times with backoff (about 7s).
		await screen.findByText("Failed to list templates.", undefined, {
			timeout: 10_000,
		});
	},
};
