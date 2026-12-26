// This file is fork code: tests for the fork-chat-stored-files experiment's
// section in the deployment settings of Coder Agents.

import { act, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClientProvider } from "react-query";
import { afterEach, expect, it, vi } from "vitest";
import * as storedFilesApi from "#/api/forkChatStoredFiles";
import { forkChatStoredFilesConfig } from "#/api/queries/forkChatStoredFiles";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
	mockApiQueryError,
} from "#/testHelpers/entities";
import {
	createTestQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import { CoderAgentsPageView } from "./CoderAgentsPageView";

const mib = 1024 * 1024;
const { queryKey } = forkChatStoredFilesConfig();

const renderSettings = ({ on = true, canEdit = true } = {}) => {
	const get = vi
		.spyOn(storedFilesApi, "getForkChatStoredFilesConfig")
		.mockResolvedValue({ max_bytes: 50 * mib });
	const put = vi
		.spyOn(storedFilesApi, "updateForkChatStoredFilesConfig")
		.mockResolvedValue(undefined);
	const queryClient = createTestQueryClient();
	renderComponent(
		<QueryClientProvider client={queryClient}>
			<DashboardContext.Provider
				value={{
					entitlements: MockEntitlements,
					experiments: on ? ["fork-chat-stored-files"] : [],
					appearance: MockAppearanceConfig,
					buildInfo: MockBuildInfo,
					organizations: [MockDefaultOrganization],
					showOrganizations: false,
					canViewOrganizationSettings: false,
				}}
			>
				<CoderAgentsPageView
					organizations={[]}
					onSelectOrganization={vi.fn()}
					requestedOrganizationDenied={false}
					isOrganizationAccessLoading={false}
					canEditDeploymentConfig={canEdit}
					onSaveAdminOverrides={vi.fn()}
					isSavingAdminOverrides={false}
					isSaveAdminOverridesError={false}
					advisorConfigData={undefined}
					isAdvisorConfigLoading={false}
					isAdvisorConfigFetching={false}
					isAdvisorConfigLoadError={false}
					onSaveAdvisorConfig={vi.fn()}
					isSavingAdvisorConfig={false}
					isSaveAdvisorConfigError={false}
					saveAdvisorConfigError={null}
				/>
			</DashboardContext.Provider>
		</QueryClientProvider>,
	);
	return { get, put, queryClient };
};

const field = () => screen.findByLabelText("Maximum file size in MiB");

const enter = async (value: string) => {
	const input = await field();
	await userEvent.clear(input);
	if (value) {
		await userEvent.type(input, value);
	}
	await userEvent.tab();
};

const save = () => screen.getByRole("button", { name: "Save" });

afterEach(() => {
	vi.restoreAllMocks();
});

it.each([
	["100", 100 * mib],
	["0.5", mib / 2],
	["50.0", 50 * mib],
	[String(1 / mib), 1],
])("saves %s MiB in bytes", async (value, bytes) => {
	const { put, queryClient } = renderSettings();
	expect(await field()).toHaveValue("50");
	await enter(value);
	await userEvent.click(save());
	expect(put.mock.lastCall?.[0]).toEqual({ max_bytes: bytes });
	// The composer in this browser uses the new maximum at once.
	await waitFor(() =>
		expect(queryClient.getQueryData(queryKey)).toEqual({ max_bytes: bytes }),
	);
	await waitFor(() =>
		expect(screen.queryByRole("button", { name: "Save" })).toBeNull(),
	);
	expect(await field()).toHaveValue(String(bytes / mib));
});

it.each(["", "0", "-1", "100.1", "many"])("refuses %j", async (value) => {
	renderSettings();
	await enter(value);
	await screen.findByText("Enter a size from 1 byte to 100 MiB.");
	expect(save()).toBeDisabled();
});

it("shows the error of the server and keeps the value", async () => {
	const { put } = renderSettings();
	put.mockRejectedValue(mockApiQueryError({ message: "Not allowed." }));
	await enter("20");
	await userEvent.click(save());
	expect(await screen.findByRole("alert")).toHaveTextContent("Not allowed.");
	expect(await field()).toHaveValue("20");
});

it("takes a refetched value, but not over a draft", async () => {
	const { queryClient } = renderSettings();
	await field();
	const refetch = (max: number) =>
		act(async () => {
			queryClient.setQueryData(queryKey, { max_bytes: max * mib });
			// The query client tells the form in a later task.
			await new Promise((resolve) => setTimeout(resolve));
		});
	await refetch(30);
	expect(await field()).toHaveValue("30");
	await enter("20");
	await refetch(40);
	expect(await field()).toHaveValue("20");
});

it.each([
	["the experiment off", { on: false }],
	["no right to change the deployment settings", { canEdit: false }],
])("is hidden with %s", async (_, options) => {
	const { get } = renderSettings(options);
	await act(async () => {});
	expect(screen.queryByText("Attached files")).toBeNull();
	expect(screen.queryByRole("alert")).toBeNull();
	expect(get).not.toHaveBeenCalled();
});
