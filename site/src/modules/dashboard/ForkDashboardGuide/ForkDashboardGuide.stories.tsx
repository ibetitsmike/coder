import type { Meta, StoryObj } from "@storybook/react-vite";
import { Link, Outlet } from "react-router";
import { spyOn, userEvent, within } from "storybook/test";
import { forkDashboardGuideApi } from "#/api/forkDashboardGuide";
import type { ForkDashboardGuideID } from "#/api/typesGenerated";
import {
	MockPermissions,
	MockUserOwner,
	mockApiError,
} from "#/testHelpers/entities";
import {
	withAuthProvider,
	withDashboardProvider,
} from "#/testHelpers/storybook";
import {
	ForkDashboardGuide,
	ForkDashboardGuideTriggerSlot,
} from "./ForkDashboardGuide";
import { forkDashboardGuides } from "./forkDashboardGuideCatalog";

const meta: Meta<typeof ForkDashboardGuide> = {
	title: "modules/dashboard/ForkDashboardGuide",
	component: ForkDashboardGuide,
	decorators: [withDashboardProvider, withAuthProvider],
	render: () => (
		<ForkDashboardGuide>
			<Outlet />
		</ForkDashboardGuide>
	),
	parameters: {
		experiments: ["fork-dashboard-guide"],
		user: MockUserOwner,
		permissions: { ...MockPermissions, viewDeploymentStats: false },
		reactRouter: {
			routing: [
				{
					path: "/",
					useStoryElement: true,
					children: [
						// Stands in for the dashboard layout. Agents sits outside it.
						{
							element: (
								<>
									<ForkDashboardGuideTriggerSlot />
									<Outlet />
								</>
							),
							children: [
								{ index: true },
								{
									path: "workspaces",
									element: (
										<>
											<Link
												to="/templates/synthetic/workspace"
												data-fork-dashboard-guide="new-workspace"
											>
												New workspace
											</Link>
											<Link to="/">Home</Link>
										</>
									),
								},
								{
									path: "templates/:template/workspace",
									element: (
										<label>
											Workspace name
											<input data-fork-dashboard-guide="workspace-name" />
										</label>
									),
								},
								{
									path: "ai/settings/mcp-servers",
									element: (
										<button
											type="button"
											disabled
											data-fork-dashboard-guide="add-mcp-server"
										>
											Add server
										</button>
									),
								},
								{
									path: "ai/settings/mcp-servers/add",
									element: (
										<label>
											Display name
											<input data-fork-dashboard-guide="mcp-server-display-name" />
										</label>
									),
								},
							],
						},
						{ path: "agents", element: <p>Agents page</p> },
					],
				},
			],
		},
	},
	beforeEach: () => {
		spyOn(forkDashboardGuideApi, "ask").mockResolvedValue({
			answer: "Open the Workspaces page and choose New workspace.",
		});
	},
};

export default meta;
type Story = StoryObj<typeof ForkDashboardGuide>;

const ask = async (canvasElement: HTMLElement, question: string) => {
	const canvas = within(canvasElement);
	await userEvent.click(
		canvas.getByRole("button", { name: "Dashboard guide" }),
	);
	await userEvent.type(canvas.getByLabelText("How do I..."), question);
	await userEvent.click(canvas.getByRole("button", { name: "Ask" }));
	return canvas;
};

const answerWithGuide = (guide_id: ForkDashboardGuideID) => () => {
	spyOn(forkDashboardGuideApi, "ask").mockResolvedValue({
		answer: "Synthetic answer from the configured model.",
		guide_id,
	});
};

export const Closed: Story = {};

export const ExperimentOff: Story = {
	parameters: { experiments: [] },
};

export const Open: Story = {
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await userEvent.click(
			canvas.getByRole("button", { name: "Dashboard guide" }),
		);
	},
};

export const Asking: Story = {
	beforeEach: () => {
		spyOn(forkDashboardGuideApi, "ask").mockReturnValue(new Promise(() => {}));
	},
	play: async ({ canvasElement }) => {
		await ask(canvasElement, "How do I create a workspace?");
	},
};

export const Answered: Story = {
	play: async ({ canvasElement }) => {
		const canvas = await ask(canvasElement, "How do I create a workspace?");
		await canvas.findByText(/Open the Workspaces page/);
	},
};

export const LongAnswer: Story = {
	beforeEach: () => {
		spyOn(forkDashboardGuideApi, "ask").mockResolvedValue({
			answer: "Open the Workspaces page and choose New workspace. ".repeat(40),
		});
	},
	play: async ({ canvasElement }) => {
		const canvas = await ask(canvasElement, "How do I create a workspace?");
		await canvas.findAllByText(/Open the Workspaces page/);
	},
};

export const AskError: Story = {
	beforeEach: () => {
		spyOn(forkDashboardGuideApi, "ask").mockRejectedValue(
			mockApiError({ message: "The dashboard guide could not answer." }),
		);
	},
	play: async ({ canvasElement }) => {
		const canvas = await ask(canvasElement, "How do I create a workspace?");
		await canvas.findByText("The dashboard guide could not answer.");
	},
};

export const NoOrganization: Story = {
	parameters: { organizations: [] },
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await userEvent.click(
			canvas.getByRole("button", { name: "Dashboard guide" }),
		);
		await canvas.findByText(/not a member of an organization/);
	},
};

export const AnsweredWithGuide: Story = {
	beforeEach: answerWithGuide("create_workspace"),
	play: async ({ canvasElement }) => {
		const canvas = await ask(canvasElement, "How do I create a workspace?");
		await canvas.findByRole("button", { name: "Show me" });
	},
};

export const Found: Story = {
	beforeEach: answerWithGuide("create_workspace"),
	play: async ({ canvasElement }) => {
		const canvas = await ask(canvasElement, "How do I create a workspace?");
		await userEvent.click(
			await canvas.findByRole("button", { name: "Show me" }),
		);
		await canvas.findByText(/New workspace" button is highlighted and focused/);
	},
};

export const FoundNextStep: Story = {
	beforeEach: answerWithGuide("create_workspace"),
	play: async ({ canvasElement }) => {
		const canvas = await ask(canvasElement, "How do I create a workspace?");
		await userEvent.click(
			await canvas.findByRole("button", { name: "Show me" }),
		);
		await userEvent.click(
			await canvas.findByRole("link", { name: "New workspace" }),
		);
		await canvas.findByText(/Workspace name" field is highlighted and focused/);
	},
};

// The MCP list button is disabled in these stories, so this one starts on
// the add form, where "Show me" highlights step 2 without moving.
export const FoundOnMCPServerForm: Story = {
	beforeEach: answerWithGuide("add_mcp_server"),
	parameters: {
		reactRouter: { location: { path: "/ai/settings/mcp-servers/add" } },
	},
	play: async ({ canvasElement }) => {
		const canvas = await ask(canvasElement, "How do I add an MCP server?");
		await userEvent.click(
			await canvas.findByRole("button", { name: "Show me" }),
		);
		await canvas.findByText(/Display name" field is highlighted and focused/);
	},
};

export const OutsideGuide: Story = {
	beforeEach: answerWithGuide("create_workspace"),
	play: async ({ canvasElement }) => {
		const canvas = await ask(canvasElement, "How do I create a workspace?");
		await userEvent.click(
			await canvas.findByRole("button", { name: "Show me" }),
		);
		await userEvent.click(await canvas.findByRole("link", { name: "Home" }));
		await canvas.findByText(/This page is not part of the guide/);
	},
};

export const Missing: Story = {
	beforeEach: answerWithGuide("start_chat"),
	play: async ({ canvasElement }) => {
		const canvas = await ask(canvasElement, "How do I start a chat?");
		await userEvent.click(
			await canvas.findByRole("button", { name: "Show me" }),
		);
		await canvas.findByText(
			(content) =>
				content.endsWith(forkDashboardGuides.start_chat.steps[0].missingReason),
			{},
			{ timeout: 5000 },
		);
	},
};

export const Disabled: Story = {
	beforeEach: answerWithGuide("add_mcp_server"),
	play: async ({ canvasElement }) => {
		const canvas = await ask(canvasElement, "How do I add an MCP server?");
		await userEvent.click(
			await canvas.findByRole("button", { name: "Show me" }),
		);
		await canvas.findByText(/is disabled, so the guide did not focus it/);
	},
};

export const Denied: Story = {
	beforeEach: answerWithGuide("create_workspace"),
	parameters: {
		permissions: { createWorkspace: false },
	},
	play: async ({ canvasElement }) => {
		const canvas = await ask(canvasElement, "How do I create a workspace?");
		await userEvent.click(
			await canvas.findByRole("button", { name: "Show me" }),
		);
		await canvas.findByText(
			forkDashboardGuides.create_workspace.denial?.reason ?? "",
		);
	},
};
