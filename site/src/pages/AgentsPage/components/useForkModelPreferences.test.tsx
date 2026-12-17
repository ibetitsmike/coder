// This file is fork code: tests for the fork-model-preferences experiment's
// composer hook.

import { act, renderHook, waitFor } from "@testing-library/react";
import { QueryClientProvider } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as preferencesApi from "#/api/forkChatModelPreferences";
import { chatModelPreferences } from "#/api/queries/forkChatModelPreferences";
import type { ChatModelPreference, Experiment } from "#/api/typesGenerated";
import { toast } from "#/components/Toaster/toast";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
	MockOrganization2,
} from "#/testHelpers/entities";
import { createTestQueryClient } from "#/testHelpers/renderHelpers";
import { useForkModelPreferences } from "./useForkModelPreferences";

const orgId = MockDefaultOrganization.id;

const renderPreferences = (
	experiments: Experiment[],
	organizationId: string | undefined,
) => {
	const queryClient = createTestQueryClient();
	const hook = renderHook((id) => useForkModelPreferences(id), {
		initialProps: organizationId,
		wrapper: ({ children }: React.PropsWithChildren) => (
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
					{children}
				</DashboardContext.Provider>
			</QueryClientProvider>
		),
	});
	return { ...hook, queryClient };
};

afterEach(() => {
	vi.restoreAllMocks();
});

describe("useForkModelPreferences", () => {
	it("makes no request and returns undefined with the experiment off", async () => {
		const get = vi.spyOn(preferencesApi, "getChatModelPreferences");
		const { result } = renderPreferences([], orgId);
		await act(async () => {});
		expect(result.current).toBeUndefined();
		expect(get).not.toHaveBeenCalled();
	});

	it("makes no request without an organization", async () => {
		const get = vi.spyOn(preferencesApi, "getChatModelPreferences");
		const { result } = renderPreferences(["fork-model-preferences"], undefined);
		await act(async () => {});
		expect(result.current).toBeUndefined();
		expect(get).not.toHaveBeenCalled();
	});

	it("loads the preferences of the organization and saves a change", async () => {
		const stored: ChatModelPreference[] = [
			{ model_id: "alpha", preference: "favorite" },
		];
		const get = vi
			.spyOn(preferencesApi, "getChatModelPreferences")
			.mockImplementation(async () => [...stored]);
		const update = vi
			.spyOn(preferencesApi, "updateChatModelPreference")
			.mockImplementation(async (_, modelId, req) => {
				stored.push({ model_id: modelId, preference: req.preference });
				return [...stored];
			});
		const { result } = renderPreferences(["fork-model-preferences"], orgId);
		await waitFor(() => expect(result.current).toBeDefined());
		expect(get).toHaveBeenCalledWith(orgId, expect.anything());
		expect(result.current?.values.get("alpha")).toBe("favorite");

		act(() => result.current?.onChange("beta", "hidden"));
		await waitFor(() =>
			expect(result.current?.values.get("beta")).toBe("hidden"),
		);
		expect(update).toHaveBeenCalledWith(orgId, "beta", {
			preference: "hidden",
		});
	});

	it("keeps a pending save in its organization after a switch", async () => {
		const otherId = MockOrganization2.id;
		const storedB: ChatModelPreference[] = [
			{ model_id: "beta", preference: "favorite" },
		];
		const get = vi
			.spyOn(preferencesApi, "getChatModelPreferences")
			.mockImplementation(async (id) => (id === otherId ? [...storedB] : []));
		const savedA: ChatModelPreference[] = [
			{ model_id: "alpha", preference: "hidden" },
		];
		let resolveSave: (value: ChatModelPreference[]) => void = () => {};
		const update = vi
			.spyOn(preferencesApi, "updateChatModelPreference")
			.mockImplementation(
				() =>
					new Promise((resolve) => {
						resolveSave = resolve;
					}),
			);
		const { result, rerender, queryClient } = renderPreferences(
			["fork-model-preferences"],
			orgId,
		);
		await waitFor(() => expect(result.current).toBeDefined());
		act(() => result.current?.onChange("alpha", "hidden"));
		await waitFor(() => expect(update).toHaveBeenCalledTimes(1));

		rerender(otherId);
		await waitFor(() =>
			expect(result.current?.values.get("beta")).toBe("favorite"),
		);
		const otherFetches = get.mock.calls.filter(([id]) => id === otherId);
		await act(async () => resolveSave(savedA));

		const keyA = chatModelPreferences(orgId).queryKey;
		const keyB = chatModelPreferences(otherId).queryKey;
		expect(update).toHaveBeenCalledWith(orgId, "alpha", {
			preference: "hidden",
		});
		expect(queryClient.getQueryData(keyA)).toEqual(savedA);
		expect(queryClient.getQueryState(keyA)?.isInvalidated).toBe(true);
		expect(queryClient.getQueryData(keyB)).toEqual(storedB);
		expect(queryClient.getQueryState(keyB)?.isInvalidated).toBe(false);
		expect(get.mock.calls.filter(([id]) => id === otherId)).toHaveLength(
			otherFetches.length,
		);
		expect(result.current?.values.get("alpha")).toBeUndefined();
		expect(result.current?.values.get("beta")).toBe("favorite");
	});

	it("saves changes one at a time in click order", async () => {
		vi.spyOn(preferencesApi, "getChatModelPreferences").mockResolvedValue([]);
		const saves: Array<() => void> = [];
		const update = vi
			.spyOn(preferencesApi, "updateChatModelPreference")
			.mockImplementation(
				(_, modelId, req) =>
					new Promise((resolve) => {
						saves.push(() =>
							resolve([{ model_id: modelId, preference: req.preference }]),
						);
					}),
			);
		const { result, rerender } = renderPreferences(
			["fork-model-preferences"],
			orgId,
		);
		await waitFor(() => expect(result.current).toBeDefined());

		act(() => result.current?.onChange("alpha", "favorite"));
		act(() => result.current?.onChange("alpha", "hidden"));
		await waitFor(() => expect(update).toHaveBeenCalledTimes(1));
		await act(async () => {});
		expect(update).toHaveBeenCalledTimes(1);
		expect(update).toHaveBeenLastCalledWith(orgId, "alpha", {
			preference: "favorite",
		});

		// The queued save keeps its organization after a switch.
		rerender(MockOrganization2.id);
		await act(async () => saves[0]());
		await waitFor(() => expect(update).toHaveBeenCalledTimes(2));
		expect(update).toHaveBeenLastCalledWith(orgId, "alpha", {
			preference: "hidden",
		});
	});

	it("shows a toast when a change fails", async () => {
		vi.spyOn(preferencesApi, "getChatModelPreferences").mockResolvedValue([]);
		vi.spyOn(preferencesApi, "updateChatModelPreference").mockRejectedValue(
			new Error("boom"),
		);
		const toastError = vi.spyOn(toast, "error");
		const { result } = renderPreferences(["fork-model-preferences"], orgId);
		await waitFor(() => expect(result.current).toBeDefined());

		act(() => result.current?.onChange("alpha", "favorite"));
		await waitFor(() => expect(toastError).toHaveBeenCalled());
		expect(result.current?.values.size).toBe(0);
	});

	it("offers a retry when the first load fails", async () => {
		const get = vi
			.spyOn(preferencesApi, "getChatModelPreferences")
			.mockRejectedValueOnce(new Error("boom"))
			.mockResolvedValue([{ model_id: "alpha", preference: "favorite" }]);
		const { result } = renderPreferences(["fork-model-preferences"], orgId);
		await waitFor(() => expect(result.current?.retryLoad).toBeDefined());
		expect(result.current?.values.size).toBe(0);

		act(() => result.current?.retryLoad?.());
		await waitFor(() =>
			expect(result.current?.values.get("alpha")).toBe("favorite"),
		);
		expect(result.current?.retryLoad).toBeUndefined();
		expect(get).toHaveBeenCalledTimes(2);
	});

	it("keeps the cached preferences when a refetch fails", async () => {
		const get = vi
			.spyOn(preferencesApi, "getChatModelPreferences")
			.mockResolvedValueOnce([{ model_id: "alpha", preference: "hidden" }])
			.mockRejectedValue(new Error("boom"));
		const { result, queryClient } = renderPreferences(
			["fork-model-preferences"],
			orgId,
		);
		await waitFor(() =>
			expect(result.current?.values.get("alpha")).toBe("hidden"),
		);

		await act(() =>
			queryClient.refetchQueries({
				queryKey: chatModelPreferences(orgId).queryKey,
			}),
		);
		await waitFor(() => expect(get).toHaveBeenCalledTimes(2));
		expect(
			queryClient.getQueryState(chatModelPreferences(orgId).queryKey)?.status,
		).toBe("error");
		expect(result.current?.values.get("alpha")).toBe("hidden");
		expect(result.current?.retryLoad).toBeUndefined();
	});
});
