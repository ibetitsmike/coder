import type { Meta, StoryObj } from "@storybook/react-vite";
import { screen, spyOn, userEvent } from "storybook/test";
import { forkDashboardGuideApi } from "#/api/forkDashboardGuide";
import {
	DropdownMenu,
	DropdownMenuContent,
	DropdownMenuTrigger,
} from "#/components/DropdownMenu/DropdownMenu";
import { MockUserOwner, mockApiError } from "#/testHelpers/entities";
import {
	withAuthProvider,
	withDashboardProvider,
} from "#/testHelpers/storybook";
import {
	ForkDashboardGuide,
	ForkDashboardGuideMenuItem,
} from "./ForkDashboardGuide";

const meta: Meta<typeof ForkDashboardGuide> = {
	title: "modules/dashboard/ForkDashboardGuide",
	component: ForkDashboardGuide,
	decorators: [withDashboardProvider, withAuthProvider],
	render: () => (
		<>
			<DropdownMenu>
				<DropdownMenuTrigger>User menu</DropdownMenuTrigger>
				<DropdownMenuContent>
					<ForkDashboardGuideMenuItem />
				</DropdownMenuContent>
			</DropdownMenu>
			<ForkDashboardGuide />
		</>
	),
	parameters: {
		experiments: ["fork-dashboard-guide"],
		user: MockUserOwner,
	},
	beforeEach: () => {
		spyOn(forkDashboardGuideApi, "ask").mockResolvedValue({
			answer: "Open the Workspaces page and choose New workspace.",
		});
	},
};

export default meta;
type Story = StoryObj<typeof ForkDashboardGuide>;

// The menu renders in a portal, so the plays use screen.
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
