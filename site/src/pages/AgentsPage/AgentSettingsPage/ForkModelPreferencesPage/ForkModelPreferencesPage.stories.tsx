// This file is fork code: stories for the fork-model-preferences experiment's
// settings page.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { spyOn } from "storybook/test";
import { reactRouterParameters } from "storybook-addon-remix-react-router";
import { API } from "#/api/api";
import { organizationChatModelsKey } from "#/api/queries/chats";
import { chatModelPreferences } from "#/api/queries/forkChatModelPreferences";
import type { ChatModel } from "#/api/typesGenerated";
import {
	MockChatModel,
	MockChatModelProviderDescriptor,
} from "#/testHelpers/chatModels";
import {
	MockDefaultOrganization,
	MockOrganization2,
	MockUserMember,
	mockApiError,
} from "#/testHelpers/entities";
import {
	withAuthProvider,
	withDashboardProvider,
} from "#/testHelpers/storybook";
import ForkModelPreferencesPage from "./ForkModelPreferencesPage";

const orgId = MockDefaultOrganization.id;

const MockAlphaModel: ChatModel = {
	...MockChatModel,
	id: "alpha",
	organization_id: orgId,
	model: "alpha",
	display_name: "Alpha",
};

const MockBetaModel: ChatModel = {
	...MockAlphaModel,
	id: "beta",
	model: "beta",
	display_name: "Beta",
};

const MockGammaModel: ChatModel = {
	...MockAlphaModel,
	id: "gamma",
	model: "gamma",
	display_name: "Gamma",
};

const MockDisabledModel: ChatModel = {
	...MockAlphaModel,
	id: "off",
	model: "off",
	display_name: "Disabled model",
	enabled: false,
};

const meta = {
	title: "pages/AgentsPage/ForkModelPreferencesPage",
	component: ForkModelPreferencesPage,
	decorators: [withAuthProvider, withDashboardProvider],
	parameters: {
		experiments: ["fork-model-preferences"],
		user: { ...MockUserMember, organization_ids: [orgId] },
		organizations: [MockDefaultOrganization],
		reactRouter: reactRouterParameters({
			location: { path: "/agents/settings/model-preferences" },
			routing: { path: "/agents/settings/model-preferences" },
		}),
	},
} satisfies Meta<typeof ForkModelPreferencesPage>;

export default meta;
type Story = StoryObj<typeof meta>;

export const FavoritesAndHidden: Story = {
	parameters: {
		queries: [
			{
				key: organizationChatModelsKey(orgId),
				data: {
					models: [
						MockAlphaModel,
						MockBetaModel,
						MockGammaModel,
						MockDisabledModel,
					],
					providers: [MockChatModelProviderDescriptor],
					unsupported_providers: [],
				},
			},
			{
				key: chatModelPreferences(orgId).queryKey,
				data: [
					{ model_id: MockGammaModel.id, preference: "favorite" },
					{ model_id: MockAlphaModel.id, preference: "hidden" },
				],
			},
		],
	},
};

export const NoModels: Story = {
	parameters: {
		queries: [
			{
				key: organizationChatModelsKey(orgId),
				data: {
					models: [MockDisabledModel],
					providers: [MockChatModelProviderDescriptor],
					unsupported_providers: [],
				},
			},
			{ key: chatModelPreferences(orgId).queryKey, data: [] },
		],
	},
};

export const MultipleOrganizations: Story = {
	parameters: {
		user: {
			...MockUserMember,
			organization_ids: [orgId, MockOrganization2.id],
		},
		organizations: [MockDefaultOrganization, MockOrganization2],
		queries: [
			{
				key: organizationChatModelsKey(orgId),
				data: {
					models: [MockAlphaModel, MockBetaModel],
					providers: [MockChatModelProviderDescriptor],
					unsupported_providers: [],
				},
			},
			{
				key: chatModelPreferences(orgId).queryKey,
				data: [{ model_id: MockBetaModel.id, preference: "favorite" }],
			},
		],
	},
};

export const Loading: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockReturnValue(new Promise(() => {}));
	},
};

export const LoadError: Story = {
	parameters: {
		queries: [
			{
				key: organizationChatModelsKey(orgId),
				data: {
					models: [MockAlphaModel],
					providers: [MockChatModelProviderDescriptor],
					unsupported_providers: [],
				},
			},
		],
	},
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockRejectedValue(
			mockApiError({ message: "Failed to load your model preferences." }),
		);
	},
};
