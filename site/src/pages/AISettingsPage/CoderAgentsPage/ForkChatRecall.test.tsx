// This file is fork code: tests for the fork-chat-recall experiment's
// organization chat recall section.

import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClientProvider } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import { API } from "#/api/api";
import * as forkChatRecallApi from "#/api/forkChatRecall";
import { organizationChatRecallKey } from "#/api/queries/forkChatRecall";
import { organizationsPermissions } from "#/api/queries/organizations";
import type { Experiment, ForkChatRecall } from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import {
	MockEmbeddingProvider,
	MockForkChatRecallSettings,
} from "#/testHelpers/forkChatRecall";
import {
	createTestQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import { ForkOrganizationAgentSettings } from "./ForkOrganizationAgentSettings";

const orgId = MockDefaultOrganization.id;

type RenderOptions = {
	experiments?: Experiment[];
	canView?: boolean;
	recall?: ForkChatRecall;
};

const renderSetting = ({
	experiments = ["fork-chat-recall"],
	canView = true,
	recall = { settings: null },
}: RenderOptions = {}) => {
	const getRecall = vi
		.spyOn(forkChatRecallApi, "getOrganizationChatRecall")
		.mockResolvedValue(recall);
	const updateRecall = vi
		.spyOn(forkChatRecallApi, "updateOrganizationChatRecall")
		.mockImplementation(async (_, settings) => ({ settings }));
	const deleteRecall = vi
		.spyOn(forkChatRecallApi, "deleteOrganizationChatRecall")
		.mockResolvedValue();
	vi.spyOn(API, "getAIProviders").mockResolvedValue([MockEmbeddingProvider]);
	vi.spyOn(API, "checkAuthorization").mockResolvedValue({
		[`${orgId}.viewChatModelConfigs`]: canView,
	});
	const queryClient = createTestQueryClient();
	// The Coder Agents page fetches these permissions before it renders the
	// section, so they are already cached when it mounts.
	queryClient.setQueryData(organizationsPermissions([orgId]).queryKey, {
		[orgId]: { viewChatModelConfigs: canView },
	});
	renderComponent(
		<QueryClientProvider client={queryClient}>
			<DashboardContext.Provider
				value={{
					entitlements: MockEntitlements,
					experiments,
					appearance: MockAppearanceConfig,
					buildInfo: MockBuildInfo,
					organizations: [MockDefaultOrganization],
					showOrganizations: false,
					canViewOrganizationSettings: false,
				}}
			>
				<ForkOrganizationAgentSettings
					organization={MockDefaultOrganization}
					canEdit
				/>
			</DashboardContext.Provider>
		</QueryClientProvider>,
	);
	return { getRecall, updateRecall, deleteRecall, queryClient };
};

afterEach(() => {
	vi.restoreAllMocks();
});

describe("ForkChatRecall", () => {
	it("turns recall on with a provider and an embedding model", async () => {
		const { updateRecall, queryClient } = renderSetting();
		const user = userEvent.setup();

		await user.click(await screen.findByRole("combobox", { name: "Provider" }));
		await user.click(
			screen.getByRole("option", { name: MockEmbeddingProvider.display_name }),
		);
		await user.type(
			screen.getByRole("textbox", { name: "Embedding model" }),
			MockForkChatRecallSettings.embedding_model,
		);
		await user.click(screen.getByRole("button", { name: "Save" }));

		expect(updateRecall.mock.lastCall).toStrictEqual([
			orgId,
			MockForkChatRecallSettings,
		]);
		await waitFor(() =>
			expect(
				queryClient.getQueryData(organizationChatRecallKey(orgId)),
			).toStrictEqual({ settings: MockForkChatRecallSettings }),
		);
	});

	it("turns recall off only after a confirmation", async () => {
		const { deleteRecall, queryClient } = renderSetting({
			recall: { settings: MockForkChatRecallSettings },
		});
		const user = userEvent.setup();

		await user.click(await screen.findByRole("button", { name: "Turn off" }));
		const dialog = within(await screen.findByRole("dialog"));
		expect(deleteRecall).not.toHaveBeenCalled();
		await user.click(dialog.getByRole("button", { name: "Turn off" }));

		await waitFor(() => expect(deleteRecall).toHaveBeenCalledWith(orgId));
		await waitFor(() =>
			expect(
				queryClient.getQueryData(organizationChatRecallKey(orgId)),
			).toStrictEqual({ settings: null }),
		);
	});

	it("keeps an unsaved edit when the setting is refetched", async () => {
		const { queryClient } = renderSetting({
			recall: { settings: MockForkChatRecallSettings },
		});
		const user = userEvent.setup();

		const model = await screen.findByRole("textbox", {
			name: "Embedding model",
		});
		await user.type(model, "-draft");
		// Another administrator turned recall off in the meantime.
		queryClient.setQueryData(organizationChatRecallKey(orgId), {
			settings: null,
		});
		await screen.findByText(/Chat recall is off/);

		expect(model).toHaveValue(
			`${MockForkChatRecallSettings.embedding_model}-draft`,
		);
	});

	it.each([
		{ name: "fork-chat-recall is off", options: { experiments: [] } },
		{ name: "the member cannot read it", options: { canView: false } },
	])("does not request the setting while $name", ({ options }) => {
		const { getRecall } = renderSetting(options);

		expect(getRecall).not.toHaveBeenCalled();
	});
});
