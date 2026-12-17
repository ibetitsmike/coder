// This file is fork code: tests for the fork-model-preferences experiment's
// composer hook.

import { act, renderHook, waitFor } from "@testing-library/react";
import { QueryClientProvider } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as preferencesApi from "#/api/forkChatModelPreferences";
import type { ChatModelPreference, Experiment } from "#/api/typesGenerated";
import { toast } from "#/components/Toaster/toast";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import { createTestQueryClient } from "#/testHelpers/renderHelpers";
import { useForkModelPreferences } from "./useForkModelPreferences";

const orgId = MockDefaultOrganization.id;

const renderPreferences = (
	experiments: Experiment[],
	organizationId: string | undefined,
) => {
	const queryClient = createTestQueryClient();
	return renderHook(() => useForkModelPreferences(organizationId), {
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
});
