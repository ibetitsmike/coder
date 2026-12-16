// This file is fork code: stories for the fork-project-templates
// experiment's template choice on the create_workspace card.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { userEvent, within } from "storybook/test";
import { reactRouterParameters } from "storybook-addon-remix-react-router";
import { withDashboardProvider } from "#/testHelpers/storybook";
import { Tool } from "./Tool";

const meta: Meta<typeof Tool> = {
	title:
		"pages/AgentsPage/ChatElements/tools/ForkCreateWorkspaceTemplateChoice",
	component: Tool,
	args: {
		name: "create_workspace",
		status: "completed",
		isError: false,
		organizationId: "organization-id",
		mcpServers: [],
		subagentTitles: new Map(),
		subagentVariants: new Map(),
		shellToolDisplayMode: "auto",
		codeDiffDisplayMode: "auto",
	},
	parameters: {
		reactRouter: reactRouterParameters({ routing: { path: "/" } }),
	},
	decorators: [
		(Story) => (
			<div className="mx-auto w-full max-w-3xl py-6 font-sans text-xs">
				<Story />
			</div>
		),
		withDashboardProvider,
	],
};
export default meta;
type Story = StoryObj<typeof Tool>;

const expand: Story["play"] = async ({ canvasElement }) => {
	await userEvent.click(
		within(canvasElement).getByRole("button", { name: /Created/ }),
	);
};

const mockCreatedResult = {
	created: true,
	owner_name: "admin",
	workspace_name: "launch-docs",
	template_id: "c6d67e98-83ea-49f0-8812-e4abae2b68bc",
	template_name: "docker",
	template_display_name: "Docker",
};

export const ProjectDefault: Story = {
	args: {
		result: { ...mockCreatedResult, template_source: "project_default" },
	},
	play: expand,
};

export const OverrideWithReason: Story = {
	args: {
		result: {
			...mockCreatedResult,
			template_name: "kubernetes-gpu",
			template_display_name: "Kubernetes GPU",
			template_source: "override",
			template_reason:
				"The task trains a model, and only this template has a GPU.",
		},
	},
	play: expand,
};

export const NoTemplateChoice: Story = {
	args: {
		result: {
			created: true,
			owner_name: "admin",
			workspace_name: "launch-docs",
		},
	},
};
