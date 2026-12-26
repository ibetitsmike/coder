// This file is fork code: tests for the fork-chat-stored-files experiment's
// section in the deployment settings of Coder Agents.

import { act, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClientProvider } from "react-query";
import { afterEach, expect, it, vi } from "vitest";
import * as storedFilesApi from "#/api/forkChatStoredFiles";
import { forkChatStoredFilesConfigKey } from "#/api/queries/forkChatStoredFiles";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { createDeferred } from "#/testHelpers/deferred";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
	mockApiQueryError,
} from "#/testHelpers/entities";
import { MockStoredFilesConfig } from "#/testHelpers/forkStoredFiles";
import {
	createTestQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import { CoderAgentsPageView } from "./CoderAgentsPageView";

const mib = 1024 * 1024;

const renderSettings = ({ on = true, canEdit = true } = {}) => {
	const get = vi
		.spyOn(storedFilesApi, "getForkChatStoredFilesConfig")
		.mockResolvedValue(MockStoredFilesConfig);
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
	await userEvent.type(input, value);
};

const save = () =>
	userEvent.click(screen.getByRole("button", { name: "Save" }));

afterEach(() => {
	vi.restoreAllMocks();
});

it.each([
	["100", 100 * mib],
	["0.5", mib / 2],
	["12.0", MockStoredFilesConfig.max_bytes],
	[String(1 / mib), 1],
])("saves %s MiB in bytes", async (value, bytes) => {
	const { put, queryClient } = renderSettings();
	await enter(`${value}{Enter}`);
	await waitFor(() =>
		expect(put.mock.lastCall?.[0]).toEqual({ max_bytes: bytes }),
	);
	// The composer in this browser uses the new maximum at once.
	await waitFor(() =>
		expect(queryClient.getQueryData(forkChatStoredFilesConfigKey)).toEqual({
			max_bytes: bytes,
		}),
	);
});

it.each(["", "0", "-1", "100.1", "many"])("does not send %j", async (value) => {
	const { put } = renderSettings();
	await enter(`${value}{Enter}`);
	await act(async () => {});
	expect(put).not.toHaveBeenCalled();
});

it("sends the same value again after an error of the server", async () => {
	const { put } = renderSettings();
	put.mockRejectedValue(mockApiQueryError({ message: "Not allowed." }));
	await enter("20");
	await save();
	await act(async () => {});
	await save();
	expect(put.mock.calls.map(([req]) => req)).toEqual([
		{ max_bytes: 20 * mib },
		{ max_bytes: 20 * mib },
	]);
});

it("takes a refetched value, but not over a draft", async () => {
	const { put, queryClient } = renderSettings();
	const refetch = (max: number) =>
		act(async () => {
			queryClient.setQueryData(forkChatStoredFilesConfigKey, {
				max_bytes: max * mib,
			});
			// The query client tells the form in a later task.
			await new Promise((resolve) => setTimeout(resolve));
		});
	const input = await field();
	await refetch(3);
	// The new digit goes behind the refetched 3.
	await userEvent.type(input, "5");
	await refetch(40);
	await save();
	expect(put.mock.lastCall?.[0]).toEqual({ max_bytes: 35 * mib });
});

it("keeps a draft when a refetch fails", async () => {
	const { get, put, queryClient } = renderSettings();
	await enter("20");
	get.mockRejectedValue(mockApiQueryError({ message: "Unavailable." }));
	await act(() =>
		queryClient.invalidateQueries({ queryKey: forkChatStoredFilesConfigKey }),
	);
	await save();
	expect(put.mock.lastCall?.[0]).toEqual({ max_bytes: 20 * mib });
});

it("keeps the saved value when an older refetch answers late", async () => {
	const { get, queryClient } = renderSettings();
	await field();
	const refetch = createDeferred<typeof MockStoredFilesConfig>();
	get.mockReturnValue(refetch.promise);
	void queryClient.invalidateQueries({
		queryKey: forkChatStoredFilesConfigKey,
	});
	expect(get).toHaveBeenCalledTimes(2);

	const saved = { max_bytes: 20 * mib };
	await enter("20{Enter}");
	const cached = () => queryClient.getQueryData(forkChatStoredFilesConfigKey);
	await waitFor(() => expect(cached()).toEqual(saved));
	await act(async () => refetch.resolve(MockStoredFilesConfig));
	expect(cached()).toEqual(saved);
});

it.each([
	["the experiment off", { on: false }],
	["no right to change the deployment settings", { canEdit: false }],
])("requests nothing with %s", async (_, options) => {
	const { get } = renderSettings(options);
	await act(async () => {});
	expect(get).not.toHaveBeenCalled();
});
