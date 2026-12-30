import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, screen, userEvent } from "storybook/test";
import { preferenceSettingsKey } from "#/api/queries/users";
import { MockUserPreferenceSettings } from "#/testHelpers/entities";
import {
	withDashboardProvider,
	withProxyProvider,
} from "#/testHelpers/storybook";
import fixtures from "../utils/forkSecretFixtures.json";
import { AgentChatInput } from "./AgentChatInput";

// A synthetic value from the fixtures, joined at run time so the source holds
// no whole credential.
const githubMessage =
	fixtures.secrets
		.find((secret) => secret.name === "GitHub classic token")
		?.parts.join("") ?? "";

const typeMessage = async () => {
	await userEvent.click(
		await screen.findByRole("textbox", { name: "Chat message" }),
	);
	await userEvent.paste(githubMessage);
};

const meta: Meta<typeof AgentChatInput> = {
	title: "pages/AgentsPage/ForkSecretWarning",
	component: AgentChatInput,
	decorators: [withDashboardProvider, withProxyProvider()],
	parameters: {
		experiments: ["fork-secret-warnings"],
		queries: [
			{
				key: preferenceSettingsKey,
				data: MockUserPreferenceSettings,
			},
		],
	},
	args: {
		onSend: fn(),
		onContentChange: fn(),
		onModelChange: fn(),
		initialValue: "",
		isDisabled: false,
		isLoading: false,
		selectedModel: "model-config-1",
		modelOptions: [
			{
				id: "model-config-1",
				provider: "openai",
				model: "gpt-4o",
				displayName: "GPT-4o",
			},
		],
		modelSelectorPlaceholder: "Select model",
		hasModelOptions: true,
		planModeEnabled: false,
		onPlanModeToggle: fn(),
		isModelCatalogLoading: false,
	},
};

export default meta;
type Story = StoryObj<typeof AgentChatInput>;

export const CredentialInDraft: Story = {
	play: async () => {
		await typeMessage();
		await screen.findByRole("status");
	},
};

export const SendHeld: Story = {
	play: async () => {
		await typeMessage();
		await userEvent.keyboard("{Enter}");
		await screen.findByRole("button", { name: "Send anyway" });
	},
};
