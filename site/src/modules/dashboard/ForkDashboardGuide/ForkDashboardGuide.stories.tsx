import type { Meta, StoryObj } from "@storybook/react-vite";
import { spyOn, userEvent, within } from "storybook/test";
import { forkDashboardGuideApi } from "#/api/forkDashboardGuide";
import {
	MockPermissions,
	MockUserOwner,
	mockApiError,
} from "#/testHelpers/entities";
import {
	withAuthProvider,
	withDashboardProvider,
} from "#/testHelpers/storybook";
import { ForkDashboardGuide } from "./ForkDashboardGuide";

const meta: Meta<typeof ForkDashboardGuide> = {
	title: "modules/dashboard/ForkDashboardGuide",
	component: ForkDashboardGuide,
	decorators: [withDashboardProvider, withAuthProvider],
	parameters: {
		experiments: ["fork-dashboard-guide"],
		user: MockUserOwner,
		permissions: { ...MockPermissions, viewDeploymentStats: false },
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
