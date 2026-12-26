import type { Meta, StoryObj } from "@storybook/react-vite";
import { Link, Outlet } from "react-router";
import { screen, spyOn, userEvent, waitFor } from "storybook/test";
import { API } from "#/api/api";
import { forkDashboardGuideApi } from "#/api/forkDashboardGuide";
import type { ForkDashboardGuideID } from "#/api/typesGenerated";
import {
	DropdownMenu,
	DropdownMenuContent,
	DropdownMenuTrigger,
} from "#/components/DropdownMenu/DropdownMenu";
import { MockChat, MockMCPServerConfig } from "#/testHelpers/chatEntities";
import {
	MockPermissions,
	MockTemplate,
	MockTemplateVersionParameter1,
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
	},
};

export default meta;
type Story = StoryObj<typeof ForkDashboardGuide>;

const openGuide = async () => {
	await userEvent.click(screen.getByRole("button", { name: "User menu" }));
	await userEvent.click(
		await screen.findByRole("menuitem", { name: "Dashboard guide" }),
	);
	// While the menu closes, it swallows the first click outside of it.
	await waitFor(() => {
		if (screen.queryByRole("menu")) {
			throw new Error("The user menu is still open.");
		}
	});
};

const ask = async (question: string) => {
	await openGuide();
	await userEvent.type(await screen.findByLabelText("How do I..."), question);
	await userEvent.click(screen.getByRole("button", { name: "Ask" }));
};

const findShowMe = () => screen.findByRole("button", { name: "Show me" });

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
		await findShowMe();
	},
};

export const Found: Story = {
	beforeEach: answerWithGuide("create_workspace"),
	play: async () => {
		await ask("How do I create a workspace?");
		await userEvent.click(await findShowMe());
		await screen.findByText(/New workspace" button is highlighted and focused/);
	},
};

export const FoundNextStep: Story = {
	beforeEach: answerWithGuide("create_workspace"),
	play: async () => {
		await ask("How do I create a workspace?");
		await userEvent.click(await findShowMe());
		await userEvent.click(
			await screen.findByRole("link", { name: "New workspace" }),
		);
		await screen.findByText(/Workspace name" field is highlighted and focused/);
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
		await userEvent.click(await findShowMe());
		await screen.findByText(/Display name" field is highlighted and focused/);
	},
};

export const OutsideGuide: Story = {
	beforeEach: answerWithGuide("create_workspace"),
	play: async () => {
		await ask("How do I create a workspace?");
		await userEvent.click(await findShowMe());
		await userEvent.click(await screen.findByRole("link", { name: "Home" }));
		await screen.findByText(/This page is not part of the guide/);
	},
};

export const Missing: Story = {
	beforeEach: answerWithGuide("start_chat"),
	play: async () => {
		await ask("How do I start a chat?");
		await userEvent.click(await findShowMe());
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
		await userEvent.click(await findShowMe());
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
		await userEvent.click(await findShowMe());
		await screen.findByText(
			forkDashboardGuides.create_workspace.denial?.reason ?? "",
		);
	},
};

const reviewChat = async () => {
	await ask("How do I start a chat?");
	await findShowMe();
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

/** The dialog stays open with its buttons disabled while the request runs. */
export const ActionPending: Story = {
	beforeEach: () => {
		answerWithGuide("start_chat")();
		spyOn(forkDashboardGuideApi, "confirm").mockReturnValue(
			new Promise(() => {}),
		);
	},
	play: async () => {
		await userEvent.click(await reviewChat());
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

/** The chat request went out but its response was lost. */
export const ActionChatMayExist: Story = {
	beforeEach: () => {
		answerWithGuide("start_chat")();
		spyOn(forkDashboardGuideApi, "confirm").mockResolvedValue();
		spyOn(API.experimental, "createChat").mockRejectedValue(
			new Error("Network Error"),
		);
	},
	play: async () => {
		await userEvent.click(await reviewChat());
		await screen.findByRole("link", { name: "Check your chats" });
	},
};

export const ActionDone: Story = {
	beforeEach: () => {
		answerWithGuide("start_chat")();
		spyOn(forkDashboardGuideApi, "confirm").mockResolvedValue();
		spyOn(API.experimental, "createChat").mockResolvedValue(MockChat);
	},
	play: async () => {
		await userEvent.click(await reviewChat());
		await screen.findByRole("link", { name: "Open the chat" });
	},
};

const answerWithWorkspace = () => {
	answerWithGuide("create_workspace")();
	spyOn(API, "getTemplates").mockResolvedValue([MockTemplate]);
	spyOn(API, "getTemplateVersionRichParameters").mockResolvedValue([]);
	spyOn(API, "getTemplateVersionExternalAuth").mockResolvedValue([]);
};

const fillWorkspace = async () => {
	await ask("How do I create a workspace?");
	await findShowMe();
	await userEvent.click(
		await screen.findByRole("radio", { name: "Test Template (test-template)" }),
	);
	await userEvent.type(
		screen.getByLabelText("Workspace name"),
		"synthetic-workspace",
	);
};

const reviewWorkspace = async () => {
	await fillWorkspace();
	await userEvent.click(screen.getByRole("button", { name: "Review" }));
	return screen.findByRole("button", { name: "Confirm" });
};

export const WorkspaceReview: Story = {
	beforeEach: answerWithWorkspace,
	play: async () => {
		await reviewWorkspace();
	},
};

export const WorkspaceNoTemplates: Story = {
	beforeEach: () => {
		answerWithWorkspace();
		spyOn(API, "getTemplates").mockResolvedValue([]);
	},
	play: async () => {
		await ask("How do I create a workspace?");
		await findShowMe();
		await screen.findByText("No templates you can use in this organization.");
	},
};

/** The panel sends no parameter values, so it links to the create page. */
export const WorkspaceNeedsCreatePage: Story = {
	beforeEach: () => {
		answerWithWorkspace();
		spyOn(API, "getTemplateVersionRichParameters").mockResolvedValue([
			{ ...MockTemplateVersionParameter1, required: true },
		]);
	},
	play: async () => {
		await fillWorkspace();
		await screen.findByRole("link", { name: "Use the template's create page" });
	},
};

export const WorkspaceRefused: Story = {
	beforeEach: () => {
		answerWithWorkspace();
		spyOn(forkDashboardGuideApi, "confirm").mockResolvedValue();
		spyOn(API, "createWorkspace").mockRejectedValue(
			mockApiError({ message: "Workspace name already exists." }),
		);
	},
	play: async () => {
		await userEvent.click(await reviewWorkspace());
		await screen.findByText("Workspace name already exists.");
	},
};

/** The workspace request went out but its response was lost. */
export const WorkspaceMayExist: Story = {
	beforeEach: () => {
		answerWithWorkspace();
		spyOn(forkDashboardGuideApi, "confirm").mockResolvedValue();
		spyOn(API, "createWorkspace").mockRejectedValue(new Error("Network Error"));
	},
	play: async () => {
		await userEvent.click(await reviewWorkspace());
		await screen.findByRole("link", { name: "Check your workspaces" });
	},
};

const fillServer = async (origin: string, name = "Synthetic MCP") => {
	await ask("How do I add an MCP server?");
	await findShowMe();
	await userEvent.type(await screen.findByLabelText("Server name"), name);
	await userEvent.type(screen.getByLabelText("Server origin"), origin);
};

const reviewServer = async (name?: string) => {
	await fillServer("https://mcp.example.com", name);
	await userEvent.click(screen.getByRole("button", { name: "Review" }));
	return screen.findByRole("button", { name: "Confirm" });
};

/** An origin with credentials keeps Review disabled. */
export const ServerInvalidOrigin: Story = {
	beforeEach: answerWithGuide("add_mcp_server"),
	play: async () => {
		await fillServer("https://user:secret@mcp.example.com");
	},
};

export const ServerReview: Story = {
	beforeEach: answerWithGuide("add_mcp_server"),
	play: async () => {
		await reviewServer();
	},
};

/** A name with no ASCII letters or digits takes its slug from the host. */
export const ServerReviewHostSlug: Story = {
	beforeEach: answerWithGuide("add_mcp_server"),
	play: async () => {
		await reviewServer("工具");
	},
};

export const ServerDone: Story = {
	beforeEach: () => {
		answerWithGuide("add_mcp_server")();
		spyOn(forkDashboardGuideApi, "confirm").mockResolvedValue();
		spyOn(API.experimental, "createMCPServerConfig").mockResolvedValue(
			MockMCPServerConfig,
		);
	},
	play: async () => {
		await userEvent.click(await reviewServer());
		await screen.findByRole("link", { name: "Open MCP servers" });
	},
};
