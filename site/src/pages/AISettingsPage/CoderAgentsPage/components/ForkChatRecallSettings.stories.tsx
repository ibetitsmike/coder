// This file is fork code: stories for the fork-chat-recall experiment's
// organization chat recall form.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, userEvent, within } from "storybook/test";
import type { AIProvider } from "#/api/typesGenerated";
import { MockAIProviderAnthropic, mockApiError } from "#/testHelpers/entities";
import {
	MockEmbeddingProvider,
	MockForkChatRecallSettings,
} from "#/testHelpers/forkChatRecall";
import { ForkChatRecallSettings } from "./ForkChatRecallSettings";

const MockDisabledEmbeddingProvider: AIProvider = {
	...MockEmbeddingProvider,
	enabled: false,
};

const MockOpenAIEmbeddingProvider: AIProvider = {
	...MockEmbeddingProvider,
	id: "0c0f6b0e-7d0e-4a3e-8f0a-5b8f6f1f3c02",
	type: "openai",
	display_name: "OpenAI",
};

const MockEnabledAnthropicProvider: AIProvider = {
	...MockAIProviderAnthropic,
	enabled: true,
};

const meta = {
	title:
		"pages/AISettingsPage/CoderAgentsPage/components/ForkChatRecallSettings",
	component: ForkChatRecallSettings,
	args: {
		recall: { settings: MockForkChatRecallSettings },
		providers: [MockEmbeddingProvider],
		isLoading: false,
		loadError: null,
		canEdit: true,
		onSave: fn(),
		isSaving: false,
		saveError: null,
		onTurnOff: fn(),
		isTurningOff: false,
	},
} satisfies Meta<typeof ForkChatRecallSettings>;

export default meta;
type Story = StoryObj<typeof ForkChatRecallSettings>;

export const On: Story = {};

export const Off: Story = {
	args: { recall: { settings: null } },
};

export const NoProvider: Story = {
	args: { recall: { settings: null }, providers: [] },
};

export const ProviderDisabledSince: Story = {
	args: { providers: [MockDisabledEmbeddingProvider] },
};

export const ProviderDeletedSince: Story = {
	args: { providers: [MockOpenAIEmbeddingProvider] },
};

// Lists neither the disabled provider nor the one without an embeddings API.
export const ProviderOptions: Story = {
	args: {
		recall: { settings: null },
		providers: [
			MockOpenAIEmbeddingProvider,
			MockDisabledEmbeddingProvider,
			MockEnabledAnthropicProvider,
		],
	},
	play: async ({ canvasElement }) => {
		await userEvent.click(
			within(canvasElement).getByRole("combobox", { name: "Provider" }),
		);
	},
};

const editModel: Story["play"] = async ({ canvasElement }) => {
	await userEvent.type(
		within(canvasElement).getByRole("textbox", { name: "Embedding model" }),
		"-v2",
	);
};

export const Edited: Story = {
	play: editModel,
};

export const Saving: Story = {
	args: { isSaving: true },
};

export const SaveError: Story = {
	args: {
		saveError: mockApiError({ message: "Invalid chat recall setting." }),
	},
	// A failed save leaves the edit in place with Save still shown.
	play: editModel,
};

export const TurnOffConfirmation: Story = {
	play: async ({ canvasElement }) => {
		await userEvent.click(
			within(canvasElement).getByRole("button", { name: "Turn off" }),
		);
	},
};

export const ReadOnly: Story = {
	args: { canEdit: false },
};

export const Loading: Story = {
	args: { recall: undefined, isLoading: true },
};

export const RefetchError: Story = {
	args: {
		loadError: mockApiError({
			message: "Failed to load the organization's chat recall setting.",
		}),
	},
};

export const LoadError: Story = {
	args: {
		recall: undefined,
		loadError: mockApiError({
			message: "Failed to load the organization's chat recall setting.",
		}),
	},
};
