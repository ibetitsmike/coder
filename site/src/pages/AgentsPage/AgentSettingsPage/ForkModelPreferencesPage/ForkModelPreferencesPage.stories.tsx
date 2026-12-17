// This file is fork code: stories for the fork-model-preferences experiment's
// settings page.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { spyOn } from "storybook/test";
import { reactRouterParameters } from "storybook-addon-remix-react-router";
import { API } from "#/api/api";
import { organizationChatModelsKey } from "#/api/queries/chats";
import { chatModelPreferences } from "#/api/queries/forkChatModelPreferences";
import type { ChatModel, ChatModelPreference } from "#/api/typesGenerated";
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

const model = (
	id: string,
	displayName: string,
	extra?: Partial<ChatModel>,
): ChatModel => ({
	...MockChatModel,
	id,
	organization_id: orgId,
	model: id,
	display_name: displayName,
	...extra,
});

const catalog = (models: ChatModel[]) => ({
	key: organizationChatModelsKey(orgId),
	data: {
		models,
		providers: [MockChatModelProviderDescriptor],
		unsupported_providers: [],
	},
});

const preferences = (data: ChatModelPreference[]) => ({
	key: chatModelPreferences(orgId).queryKey,
	data,
});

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

// Gamma is a favorite and listed first. Alpha is hidden. The disabled model
// is left out.
export const FavoritesAndHidden: Story = {
	parameters: {
		queries: [
			catalog([
				model("alpha", "Alpha"),
				model("beta", "Beta"),
				model("gamma", "Gamma"),
				model("off", "Disabled model", { enabled: false }),
			]),
			preferences([
				{ model_id: "gamma", preference: "favorite" },
				{ model_id: "alpha", preference: "hidden" },
			]),
		],
	},
};

export const NoModels: Story = {
	parameters: {
		queries: [
			catalog([model("off", "Disabled model", { enabled: false })]),
			preferences([]),
		],
	},
};

// With more than one organization, the page shows the labeled Organization
// control.
export const MultipleOrganizations: Story = {
	parameters: {
		user: {
			...MockUserMember,
			organization_ids: [orgId, MockOrganization2.id],
		},
		organizations: [MockDefaultOrganization, MockOrganization2],
		queries: [
			catalog([model("alpha", "Alpha"), model("beta", "Beta")]),
			preferences([{ model_id: "beta", preference: "favorite" }]),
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
		queries: [catalog([model("alpha", "Alpha")])],
	},
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockRejectedValue(
			mockApiError({ message: "Failed to load your model preferences." }),
		);
	},
};
