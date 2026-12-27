// This file is fork code: tests for the two switches of the
// fork-workspace-reuse experiment, each on the page that shows it.

import { act, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type React from "react";
import { QueryClientProvider } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import { API } from "#/api/api";
import {
	chatWorkspaceReusePolicyKey,
	chatWorkspaceReuseSettingsKey,
} from "#/api/queries/forkWorkspaceReuse";
import type { Experiment } from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { CoderAgentsPageView } from "#/pages/AISettingsPage/CoderAgentsPage/CoderAgentsPageView";
import { createDeferred } from "#/testHelpers/deferred";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import {
	MockWorkspaceReuseOff,
	MockWorkspaceReuseOn,
	MockWorkspaceReusePolicyOff,
	MockWorkspaceReusePolicyOn,
} from "#/testHelpers/forkWorkspaceReuse";
import {
	createPreferenceSeededQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import { AgentSettingsGeneralPageView } from "../AgentSettingsPage/AgentSettingsGeneralPage/AgentSettingsGeneralPageView";

const user = {
	name: "the switch of the user",
	page: (
		<AgentSettingsGeneralPageView
			userPromptData={{ custom_prompt: "" }}
			isLoadingUserPrompt={false}
			userPromptError={null}
			onSaveUserPrompt={vi.fn()}
			isSavingUserPrompt={false}
			isSaveUserPromptError={false}
			userDebugLoggingData={undefined}
			onSaveUserDebugLogging={vi.fn()}
			isSavingUserDebugLogging={false}
			isSaveUserDebugLoggingError={false}
		/>
	),
	label: "Use my workspaces without asking",
	path: "/api/v2/chats/fork/config/user-workspace-reuse",
	key: chatWorkspaceReuseSettingsKey,
	off: MockWorkspaceReuseOff,
	on: MockWorkspaceReuseOn,
};

const admin = {
	name: "the switch of the administrator",
	page: (
		<CoderAgentsPageView
			organizations={[]}
			onSelectOrganization={vi.fn()}
			requestedOrganizationDenied={false}
			isOrganizationAccessLoading={false}
			canEditDeploymentConfig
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
	),
	label: "Always ask before a chat uses an existing workspace",
	path: "/api/v2/chats/fork/config/workspace-reuse",
	key: chatWorkspaceReusePolicyKey,
	off: MockWorkspaceReusePolicyOff,
	on: MockWorkspaceReusePolicyOn,
};

const render = (
	page: React.ReactNode,
	{
		experiments = ["fork-workspace-reuse", "fork-versioned-parts"],
		saved = {},
	}: { experiments?: Experiment[]; saved?: Record<string, unknown> } = {},
) => {
	const values: Record<string, unknown> = {
		[user.path]: user.off,
		[admin.path]: admin.off,
		...saved,
	};
	const get = vi
		.spyOn(API.getAxiosInstance(), "get")
		.mockImplementation(async (path) => ({ data: values[path] }));
	const put = vi.spyOn(API.getAxiosInstance(), "put").mockResolvedValue({});
	const queryClient = createPreferenceSeededQueryClient();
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
				{page}
			</DashboardContext.Provider>
		</QueryClientProvider>,
	);
	return {
		get,
		put,
		queryClient,
		loads: (path: string) => get.mock.calls.filter(([p]) => p === path).length,
	};
};

const click = async (name: string) =>
	userEvent.click(await screen.findByRole("switch", { name }));

afterEach(() => {
	vi.restoreAllMocks();
});

describe.each([user, admin])("$name", ({ page, label, path, key, off, on }) => {
	it("shows the confirmed value, also when the next refresh fails", async () => {
		const { get, put, queryClient } = render(page);
		await click(label);
		await waitFor(() => expect(queryClient.getQueryData(key)).toEqual(on));

		get.mockRejectedValue(new Error("offline"));
		await act(() => queryClient.invalidateQueries({ queryKey: key }));
		expect(queryClient.getQueryState(key)).toMatchObject({
			status: "error",
			data: on,
		});

		// The switch is on, so a click turns it off.
		await click(label);
		expect(put.mock.calls).toEqual([
			[path, on],
			[path, off],
		]);
	});

	it("keeps the confirmed value when an older refresh answers late", async () => {
		const { get, queryClient } = render(page);
		await screen.findByRole("switch", { name: label });
		const older = createDeferred<{ data: unknown }>();
		get.mockReturnValue(older.promise);
		void queryClient.invalidateQueries({ queryKey: key });

		await click(label);
		await waitFor(() => expect(queryClient.getQueryData(key)).toEqual(on));
		await act(async () => older.resolve({ data: off }));

		expect(queryClient.getQueryData(key)).toEqual(on);
	});

	it("keeps the old value when a save fails", async () => {
		const { put, queryClient } = render(page);
		put.mockRejectedValue(new Error("refused"));

		await click(label);
		await waitFor(() => expect(queryClient.isMutating()).toBe(0));
		await click(label);

		expect(queryClient.getQueryData(key)).toEqual(off);
		expect(put.mock.calls).toEqual([
			[path, on],
			[path, on],
		]);
	});

	it("sends one request while a save runs", async () => {
		const { put } = render(page);
		put.mockReturnValue(new Promise(() => {}));

		await click(label);
		await click(label);

		expect(put).toHaveBeenCalledTimes(1);
	});

	it("loads the setting again with Retry", async () => {
		const { get, loads, queryClient } = render(page);
		await screen.findByRole("switch", { name: label });
		const answer = get.getMockImplementation();
		get.mockRejectedValue(new Error("offline"));
		await act(() => queryClient.resetQueries({ queryKey: key }));
		const before = loads(path);

		get.mockImplementation(async (...args) => answer?.(...args));
		await userEvent.click(await screen.findByRole("button", { name: "Retry" }));

		await waitFor(() => expect(queryClient.getQueryData(key)).toEqual(off));
		expect(loads(path)).toBe(before + 1);
	});

	it("requests nothing with the experiment off", async () => {
		const { loads } = render(page, { experiments: [] });
		await act(async () => {});

		expect(loads(user.path) + loads(admin.path)).toBe(0);
	});
});

it("loads the setting of the administrator again with Retry of the user", async () => {
	const { get, loads, queryClient } = render(user.page);
	await screen.findByRole("switch", { name: user.label });
	const answer = get.getMockImplementation();
	get.mockImplementation(async (...args) => {
		if (args[0] === admin.path) {
			throw new Error("offline");
		}
		return answer?.(...args);
	});
	await act(() => queryClient.resetQueries({ queryKey: admin.key }));
	expect(queryClient.getQueryState(admin.key)?.status).toBe("error");
	expect(queryClient.getQueryData(user.key)).toEqual(user.off);
	const before = loads(admin.path);

	get.mockImplementation(async (...args) => answer?.(...args));
	await userEvent.click(await screen.findByRole("button", { name: "Retry" }));

	await waitFor(() =>
		expect(queryClient.getQueryData(admin.key)).toEqual(admin.off),
	);
	expect(loads(admin.path)).toBe(before + 1);
});

it("lets the user turn it off while it has no effect", async () => {
	const { put } = render(user.page, {
		experiments: ["fork-workspace-reuse"],
		saved: {
			[user.path]: user.on,
			[admin.path]: admin.on,
		},
	});

	await click(user.label);

	expect(put.mock.calls).toEqual([[user.path, user.off]]);
});

it("shares the setting of the administrator with the switch of the user", async () => {
	const { loads, queryClient } = render(
		<>
			{user.page}
			{admin.page}
		</>,
	);
	const policyReaders = () =>
		queryClient
			.getQueryCache()
			.find({ queryKey: admin.key })
			?.getObserversCount();

	await click(admin.label);
	await waitFor(() =>
		expect(queryClient.getQueryData(admin.key)).toEqual(admin.on),
	);
	await click(user.label);
	await waitFor(() =>
		expect(queryClient.getQueryData(user.key)).toEqual(user.on),
	);

	// Both switches read one cached setting, so neither needs a page reload.
	expect(policyReaders()).toBe(2);
	expect(loads(admin.path)).toBe(1);
	expect(queryClient.getQueryData(admin.key)).toEqual(admin.on);
});
