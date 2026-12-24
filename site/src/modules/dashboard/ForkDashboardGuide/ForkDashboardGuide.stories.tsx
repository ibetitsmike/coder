import type { Meta, StoryObj } from "@storybook/react-vite";
import { spyOn, userEvent, within } from "storybook/test";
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

// The menu renders in a portal, so the play searches the whole body.
const openGuide = async (canvasElement: HTMLElement) => {
	const body = within(canvasElement.ownerDocument.body);
	await userEvent.click(body.getByRole("button", { name: "User menu" }));
	await userEvent.click(
		await body.findByRole("menuitem", { name: "Dashboard guide" }),
	);
	return body;
};

const ask = async (canvasElement: HTMLElement, question: string) => {
	const canvas = await openGuide(canvasElement);
	await userEvent.type(await canvas.findByLabelText("How do I..."), question);
	await userEvent.click(canvas.getByRole("button", { name: "Ask" }));
	return canvas;
};

export const Closed: Story = {};

export const ExperimentOff: Story = {
	parameters: { experiments: [] },
};

export const Open: Story = {
	play: async ({ canvasElement }) => {
		await openGuide(canvasElement);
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
		await openGuide(canvasElement);
	},
};
