import type { Meta, StoryObj } from "@storybook/react-vite";
import { Outlet } from "react-router";
import { screen, spyOn, userEvent } from "storybook/test";
import { forkDashboardGuideApi } from "#/api/forkDashboardGuide";
import {
	DropdownMenu,
	DropdownMenuContent,
	DropdownMenuTrigger,
} from "#/components/DropdownMenu/DropdownMenu";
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
									element: <button type="button">New workspace</button>,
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
};

const ask = async (question: string) => {
	await openGuide();
	await userEvent.type(await screen.findByLabelText("How do I..."), question);
	await userEvent.click(screen.getByRole("button", { name: "Ask" }));
};

const answerWithGuide = (guide_id: "create_workspace" | "start_chat") => () => {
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
		await screen.findByText("The control is highlighted and focused.");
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
			forkDashboardGuides.start_chat.missingReason,
			{},
			{ timeout: 5000 },
		);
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
