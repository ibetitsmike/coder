// This file is fork code: stories for the fork-chat-recall experiment's
// settings page.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { screen, spyOn, userEvent, within } from "storybook/test";
import { reactRouterParameters } from "storybook-addon-remix-react-router";
import { API } from "#/api/api";
import {
	chatRecallChatsPageKey,
	chatRecallExcerptsKey,
} from "#/api/queries/forkChatRecall";
import type {
	ForkChatRecallChat,
	ForkChatRecallExcerpt,
} from "#/api/typesGenerated";
import {
	MockDefaultOrganization,
	MockOrganization2,
	MockUserMember,
	mockApiError,
} from "#/testHelpers/entities";
import {
	MockForkChatRecallChat,
	MockForkChatRecallExcerpt,
	MockRemovedForkChatRecallChat,
} from "#/testHelpers/forkChatRecall";
import {
	withAuthProvider,
	withDashboardProvider,
} from "#/testHelpers/storybook";
import ForkChatRecallPage from "./ForkChatRecallPage";

const orgId = MockDefaultOrganization.id;

const MockUntitledChat: ForkChatRecallChat = {
	...MockForkChatRecallChat,
	chat_id: "untitled",
	title: "",
	excerpt_count: 1,
};

const MockLongChat: ForkChatRecallChat = {
	...MockForkChatRecallChat,
	excerpt_count: 40,
};

const MockExcerptsPage: ForkChatRecallExcerpt[] = Array.from(
	{ length: 25 },
	(_, id) => ({ ...MockForkChatRecallExcerpt, id }),
);

const meta = {
	title: "pages/AgentsPage/ForkChatRecallPage",
	component: ForkChatRecallPage,
	decorators: [withAuthProvider, withDashboardProvider],
	parameters: {
		experiments: ["fork-chat-recall"],
		user: { ...MockUserMember, organization_ids: [orgId] },
		organizations: [MockDefaultOrganization],
		reactRouter: reactRouterParameters({
			location: { path: "/agents/settings/recall" },
			routing: { path: "/agents/settings/recall" },
		}),
		queries: [
			{
				key: chatRecallChatsPageKey(orgId, 1),
				data: {
					enabled: true,
					count: 3,
					chats: [
						MockForkChatRecallChat,
						MockUntitledChat,
						MockRemovedForkChatRecallChat,
					],
				},
			},
		],
	},
} satisfies Meta<typeof ForkChatRecallPage>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Chats: Story = {};

export const RemoveConfirmation: Story = {
	play: async ({ canvasElement }) => {
		await userEvent.click(
			await within(canvasElement).findByRole("button", {
				name: `Remove ${MockForkChatRecallChat.title}`,
			}),
		);
	},
};

const openExcerpts: Story["play"] = async ({ canvasElement }) => {
	await userEvent.click(
		await within(canvasElement).findByRole("button", {
			name: `12 excerpts of ${MockForkChatRecallChat.title}`,
		}),
	);
};

export const Excerpts: Story = {
	parameters: {
		queries: [
			...meta.parameters.queries,
			{
				key: chatRecallExcerptsKey(MockForkChatRecallChat.chat_id),
				data: { pages: [MockExcerptsPage.slice(0, 12)], pageParams: [0] },
			},
		],
	},
	play: openExcerpts,
};

const openLongExcerpts = async ({
	canvasElement,
}: {
	canvasElement: HTMLElement;
}) => {
	await userEvent.click(
		await within(canvasElement).findByRole("button", {
			name: `40 excerpts of ${MockLongChat.title}`,
		}),
	);
	return screen.findByRole("button", { name: "Show more" });
};

export const ExcerptsWithMore: Story = {
	parameters: {
		queries: [
			{
				key: chatRecallChatsPageKey(orgId, 1),
				data: { enabled: true, count: 1, chats: [MockLongChat] },
			},
			{
				key: chatRecallExcerptsKey(MockForkChatRecallChat.chat_id),
				data: { pages: [MockExcerptsPage], pageParams: [0] },
			},
		],
	},
	play: async (context) => {
		(await openLongExcerpts(context)).scrollIntoView();
	},
};

export const ExcerptsLoadingMore: Story = {
	parameters: ExcerptsWithMore.parameters,
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockReturnValue(new Promise(() => {}));
	},
	play: async (context) => {
		const showMore = await openLongExcerpts(context);
		await userEvent.click(showMore);
		showMore.scrollIntoView();
	},
};

export const ExcerptsMoreError: Story = {
	parameters: ExcerptsWithMore.parameters,
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockRejectedValue(
			mockApiError({ message: "Failed to load the excerpts." }),
		);
	},
	play: async (context) => {
		await userEvent.click(await openLongExcerpts(context));
		(await screen.findByText("Failed to load the excerpts.")).scrollIntoView();
	},
};

export const ExcerptsEmpty: Story = {
	parameters: {
		queries: [
			...meta.parameters.queries,
			{
				key: chatRecallExcerptsKey(MockForkChatRecallChat.chat_id),
				data: { pages: [[]], pageParams: [0] },
			},
		],
	},
	play: openExcerpts,
};

export const ExcerptsLoading: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockReturnValue(new Promise(() => {}));
	},
	play: openExcerpts,
};

export const ExcerptsError: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockRejectedValue(
			mockApiError({ message: "Failed to load the excerpts." }),
		);
	},
	play: openExcerpts,
};

export const Empty: Story = {
	parameters: {
		queries: [
			{
				key: chatRecallChatsPageKey(orgId, 1),
				data: { enabled: true, count: 0, chats: [] },
			},
		],
	},
};

export const RecallOff: Story = {
	parameters: {
		queries: [
			{
				key: chatRecallChatsPageKey(orgId, 1),
				data: { enabled: false, count: 0, chats: [] },
			},
		],
	},
};

export const RecallOffWithRemovedChat: Story = {
	parameters: {
		queries: [
			{
				key: chatRecallChatsPageKey(orgId, 1),
				data: {
					enabled: false,
					count: 1,
					chats: [MockRemovedForkChatRecallChat],
				},
			},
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
	},
};

export const RefetchError: Story = {
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "put").mockResolvedValue({});
		spyOn(API.getAxiosInstance(), "get").mockRejectedValue(
			mockApiError({ message: "Failed to load your chats." }),
		);
	},
	// Adding a chat back refetches the list.
	play: async ({ canvasElement }) => {
		await userEvent.click(
			await within(canvasElement).findByRole("button", {
				name: `Add back ${MockRemovedForkChatRecallChat.title}`,
			}),
		);
	},
};

export const NoOrganization: Story = {
	parameters: {
		user: { ...MockUserMember, organization_ids: [] },
	},
};

export const Loading: Story = {
	parameters: { queries: [] },
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockReturnValue(new Promise(() => {}));
	},
};

export const LoadError: Story = {
	parameters: { queries: [] },
	beforeEach: () => {
		spyOn(API.getAxiosInstance(), "get").mockRejectedValue(
			mockApiError({ message: "Failed to load your chats." }),
		);
	},
};
