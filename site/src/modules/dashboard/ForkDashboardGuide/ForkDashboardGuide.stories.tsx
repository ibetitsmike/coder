import type { Meta, StoryObj } from "@storybook/react-vite";
import { Link, Outlet } from "react-router";
import { screen, spyOn, userEvent } from "storybook/test";
import { API } from "#/api/api";
import { forkDashboardGuideApi } from "#/api/forkDashboardGuide";
import type { ForkDashboardGuideID } from "#/api/typesGenerated";
import {
	DropdownMenu,
	DropdownMenuContent,
	DropdownMenuTrigger,
} from "#/components/DropdownMenu/DropdownMenu";
import { MockMCPServerConfig } from "#/testHelpers/chatEntities";
import {
	MockDefaultOrganization,
	MockOrganization2,
	MockPermissions,
	MockTemplate,
	MockUserOwner,
	mockApiError,
} from "#/testHelpers/entities";
import {
	withAuthProvider,
	withDashboardProvider,
} from "#/testHelpers/storybook";
import {
	ForkDashboardGuide,
	ForkDashboardGuideMenuItem,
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
									<DropdownMenu>
										<DropdownMenuTrigger>User menu</DropdownMenuTrigger>
										<DropdownMenuContent>
											<ForkDashboardGuideMenuItem />
										</DropdownMenuContent>
									</DropdownMenu>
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
		spyOn(API, "getTemplates").mockResolvedValue([MockTemplate]);
	},
};

export default meta;
type Story = StoryObj<typeof ForkDashboardGuide>;

const openGuide = async () => {
	await userEvent.click(screen.getByRole("button", { name: "User menu" }));
	await userEvent.click(
		await screen.findByRole("menuitem", { name: "Dashboard guide" }),
	);
};

const ask = async (question: string) => {
	await openGuide();
	await userEvent.type(await screen.findByLabelText("How do I..."), question);
	await userEvent.click(screen.getByRole("button", { name: "Ask" }));
};

const answerWithGuide = (guide_id: ForkDashboardGuideID) => () => {
	spyOn(forkDashboardGuideApi, "ask").mockResolvedValue({
		answer: "Synthetic answer from the configured model.",
		guide_id,
	});
};

export const Open: Story = {
	play: () => openGuide(),
};

export const Asking: Story = {
	beforeEach: () => {
		spyOn(forkDashboardGuideApi, "ask").mockReturnValue(new Promise(() => {}));
	},
	play: () => ask("How do I create a workspace?"),
};

export const Answered: Story = {
	play: async () => {
		await ask("How do I create a workspace?");
		await screen.findByText(/Open the Workspaces page/);
	},
};

export const LongAnswer: Story = {
	beforeEach: () => {
		spyOn(forkDashboardGuideApi, "ask").mockResolvedValue({
			answer: "Open the Workspaces page and choose New workspace. ".repeat(40),
		});
	},
	play: async () => {
		await ask("How do I create a workspace?");
		await screen.findAllByText(/Open the Workspaces page/);
	},
};

export const AskError: Story = {
	beforeEach: () => {
		spyOn(forkDashboardGuideApi, "ask").mockRejectedValue(
			mockApiError({ message: "The dashboard guide could not answer." }),
		);
	},
	play: async () => {
		await ask("How do I create a workspace?");
		await screen.findByText("The dashboard guide could not answer.");
	},
};

export const NoOrganization: Story = {
	parameters: { organizations: [] },
	play: () => openGuide(),
};

export const AnsweredWithGuide: Story = {
	beforeEach: answerWithGuide("create_workspace"),
	play: async () => {
		await ask("How do I create a workspace?");
		await screen.findByRole("button", { name: "Show me" });
	},
};

export const Found: Story = {
	beforeEach: answerWithGuide("create_workspace"),
	play: async () => {
		await ask("How do I create a workspace?");
		await userEvent.click(
			await screen.findByRole("button", { name: "Show me" }),
		);
		await screen.findByText(/New workspace" button is highlighted/);
	},
};

export const FoundNextStep: Story = {
	beforeEach: answerWithGuide("create_workspace"),
	play: async () => {
		await ask("How do I create a workspace?");
		await userEvent.click(
			await screen.findByRole("button", { name: "Show me" }),
		);
		await userEvent.click(
			await screen.findByRole("link", { name: "New workspace" }),
		);
		await screen.findByText(/Workspace name" field is highlighted/);
	},
};

// The MCP list button is disabled in these stories, so this one starts on
// the add form, where "Show me" highlights step 2 without moving.
export const FoundOnMCPServerForm: Story = {
	beforeEach: answerWithGuide("add_mcp_server"),
	parameters: {
		reactRouter: { location: { path: "/ai/settings/mcp-servers/add" } },
	},
	play: async () => {
		await ask("How do I add an MCP server?");
		await userEvent.click(
			await screen.findByRole("button", { name: "Show me" }),
		);
		await screen.findByText(/Display name" field is highlighted/);
	},
};

export const OutsideGuide: Story = {
	beforeEach: answerWithGuide("create_workspace"),
	play: async () => {
		await ask("How do I create a workspace?");
		await userEvent.click(
			await screen.findByRole("button", { name: "Show me" }),
		);
		await userEvent.click(await screen.findByRole("link", { name: "Home" }));
		await screen.findByText(/This page is not part of the guide/);
	},
};

export const Missing: Story = {
	beforeEach: answerWithGuide("start_chat"),
	play: async () => {
		await ask("How do I start a chat?");
		await userEvent.click(
			await screen.findByRole("button", { name: "Show me" }),
		);
		await screen.findByText(
			(content) =>
				content.endsWith(forkDashboardGuides.start_chat.steps[0].missingReason),
			{},
			{ timeout: 5000 },
		);
	},
};

export const Disabled: Story = {
	beforeEach: answerWithGuide("add_mcp_server"),
	play: async () => {
		await ask("How do I add an MCP server?");
		await userEvent.click(
			await screen.findByRole("button", { name: "Show me" }),
		);
		await screen.findByText(/is disabled, so the guide did not focus it/);
	},
};

export const Denied: Story = {
	beforeEach: answerWithGuide("create_workspace"),
	parameters: {
		permissions: { createWorkspace: false },
	},
	play: async () => {
		await ask("How do I create a workspace?");
		await userEvent.click(
			await screen.findByRole("button", { name: "Show me" }),
		);
		await screen.findByText(
			forkDashboardGuides.create_workspace.denial?.reason ?? "",
		);
	},
};

const reviewChat = async () => {
	await ask("How do I start a chat?");
	await userEvent.type(
		await screen.findByLabelText("Message"),
		"Summarize the synthetic fixture.{Enter}  Keep this line indented.",
	);
	await userEvent.click(screen.getByRole("button", { name: "Review" }));
	return screen.findByRole("button", { name: "Confirm" });
};

export const ActionReview: Story = {
	beforeEach: answerWithGuide("start_chat"),
	play: async () => {
		await reviewChat();
	},
};

export const ActionOrganizationSwitched: Story = {
	parameters: {
		organizations: [MockDefaultOrganization, MockOrganization2],
		user: {
			...MockUserOwner,
			organization_ids: [MockDefaultOrganization.id, MockOrganization2.id],
		},
	},
	beforeEach: () => {
		answerWithGuide("create_workspace")();
		spyOn(API, "getTemplates").mockImplementation(async (options) =>
			JSON.stringify(options).includes(MockOrganization2.id)
				? [
						{
							...MockTemplate,
							id: "org-2-template",
							name: "other-template",
							organization_id: MockOrganization2.id,
						},
					]
				: [MockTemplate],
		);
	},
	play: async () => {
		await ask("How do I create a workspace?");
		await userEvent.click(
			await screen.findByRole("radio", {
				name: "Test Template (test-template)",
			}),
		);
		await userEvent.type(
			screen.getByLabelText("New workspace name"),
			"synthetic",
		);
		await userEvent.click(
			screen.getByRole("radio", {
				name: "My Organization 2 (my-organization-2)",
			}),
		);
		await screen.findByRole("radio", {
			name: "Test Template (other-template)",
		});
	},
};

export const ActionTemplatesLoading: Story = {
	beforeEach: () => {
		answerWithGuide("create_workspace")();
		spyOn(API, "getTemplates").mockReturnValue(new Promise(() => {}));
	},
	play: async () => {
		await ask("How do I create a workspace?");
		await screen.findByText("Loading templates...");
	},
};

export const ActionTemplatesError: Story = {
	beforeEach: () => {
		answerWithGuide("create_workspace")();
		spyOn(API, "getTemplates").mockRejectedValue(
			mockApiError({ message: "Templates could not be loaded." }),
		);
	},
	play: async () => {
		await ask("How do I create a workspace?");
		await screen.findByText("Templates could not be loaded.");
	},
};

export const ActionNoTemplates: Story = {
	beforeEach: () => {
		answerWithGuide("create_workspace")();
		spyOn(API, "getTemplates").mockResolvedValue([]);
	},
	play: async () => {
		await ask("How do I create a workspace?");
		await screen.findByText(/No templates you can use/);
	},
};

const fillServer = async (origin: string, name = "Synthetic MCP") => {
	await ask("How do I add an MCP server?");
	await userEvent.type(await screen.findByLabelText("Server name"), name);
	await userEvent.type(screen.getByLabelText("Server origin"), origin);
};

export const ActionInvalidOrigin: Story = {
	beforeEach: answerWithGuide("add_mcp_server"),
	play: async () => {
		await fillServer("https://user:secret@mcp.example.com");
	},
};

export const ActionServerReview: Story = {
	beforeEach: answerWithGuide("add_mcp_server"),
	play: async () => {
		await fillServer("https://mcp.example.com");
		await userEvent.click(screen.getByRole("button", { name: "Review" }));
		await screen.findByRole("button", { name: "Confirm" });
	},
};

/** A name with no ASCII letters or digits takes its slug from the host. */
export const ActionServerReviewHostSlug: Story = {
	beforeEach: answerWithGuide("add_mcp_server"),
	play: async () => {
		await fillServer("https://mcp.example.com", "工具");
		await userEvent.click(screen.getByRole("button", { name: "Review" }));
		await screen.findByRole("button", { name: "Confirm" });
	},
};

export const ActionDenied: Story = {
	beforeEach: () => {
		answerWithGuide("start_chat")();
		spyOn(forkDashboardGuideApi, "confirm").mockRejectedValue(
			mockApiError({ message: "You may not start a chat." }),
		);
	},
	play: async () => {
		await userEvent.click(await reviewChat());
		await screen.findByText("You may not start a chat.");
	},
};

export const ActionDone: Story = {
	beforeEach: () => {
		answerWithGuide("add_mcp_server")();
		spyOn(forkDashboardGuideApi, "confirm").mockResolvedValue();
		spyOn(API.experimental, "createMCPServerConfig").mockResolvedValue(
			MockMCPServerConfig,
		);
	},
	play: async () => {
		await fillServer("https://mcp.example.com");
		await userEvent.click(screen.getByRole("button", { name: "Review" }));
		await userEvent.click(
			await screen.findByRole("button", { name: "Confirm" }),
		);
		await screen.findByRole("link", { name: "Open MCP servers" });
	},
};
