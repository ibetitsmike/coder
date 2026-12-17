// This file is fork code: tests for the fork-model-preferences experiment's
// settings page.

import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { API } from "#/api/api";
import * as preferencesApi from "#/api/forkChatModelPreferences";
import type {
	ChatModel,
	ChatModelPreference,
	Experiment,
} from "#/api/typesGenerated";
import { toast } from "#/components/Toaster/toast";
import {
	MockChatModel,
	MockChatModelProviderDescriptor,
} from "#/testHelpers/chatModels";
import {
	MockDefaultOrganization,
	MockOrganization2,
	MockUserMember,
} from "#/testHelpers/entities";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import ForkModelPreferencesPage from "./ForkModelPreferencesPage";

const MockAlphaModel: ChatModel = {
	...MockChatModel,
	id: "alpha",
	organization_id: MockDefaultOrganization.id,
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

const MockOtherOrgModel: ChatModel = {
	...MockChatModel,
	id: "other",
	organization_id: MockOrganization2.id,
	model: "other",
	display_name: "Other org model",
};

const defaultModels = [
	MockAlphaModel,
	MockBetaModel,
	MockGammaModel,
	MockDisabledModel,
];

type RenderPageOptions = {
	experiments?: Experiment[];
	preferences?: Record<string, ChatModelPreference[]>;
	route?: string;
};

const renderPage = ({
	experiments = ["fork-model-preferences"],
	preferences = {},
	route = "/agents/settings/model-preferences",
}: RenderPageOptions = {}) => {
	vi.spyOn(API, "getExperiments").mockResolvedValue(experiments);
	vi.spyOn(API, "getAuthenticatedUser").mockResolvedValue({
		...MockUserMember,
		organization_ids: [MockDefaultOrganization.id, MockOrganization2.id],
	});
	vi.spyOn(API, "getOrganizations").mockResolvedValue([
		MockDefaultOrganization,
		MockOrganization2,
	]);
	const getModels = vi
		.spyOn(API.experimental, "getChatModels")
		.mockImplementation(async (organizationId) => ({
			models:
				organizationId === MockOrganization2.id
					? [MockOtherOrgModel]
					: defaultModels,
			providers: [MockChatModelProviderDescriptor],
			unsupported_providers: [],
		}));
	const stored = new Map(
		Object.entries(preferences).map(([org, prefs]) => [org, [...prefs]]),
	);
	const getPreferences = vi
		.spyOn(preferencesApi, "getChatModelPreferences")
		.mockImplementation(async (organizationId) => [
			...(stored.get(organizationId) ?? []),
		]);
	const update = vi
		.spyOn(preferencesApi, "updateChatModelPreference")
		.mockImplementation(async (organizationId, modelId, req) => {
			const next = (stored.get(organizationId) ?? []).filter(
				(pref) => pref.model_id !== modelId,
			);
			if (req.preference !== "default") {
				next.push({ model_id: modelId, preference: req.preference });
			}
			stored.set(organizationId, next);
			return [...next];
		});
	const { router } = renderWithAuth(<ForkModelPreferencesPage />, {
		path: "/agents/settings/model-preferences",
		route,
		extraRoutes: [{ path: "/agents/settings", element: <div /> }],
	});
	return { getModels, getPreferences, update, router };
};

const orgId = MockDefaultOrganization.id;

afterEach(() => {
	vi.restoreAllMocks();
});

describe("ForkModelPreferencesPage", () => {
	it("redirects and makes no request with the experiment off", async () => {
		const { router, getPreferences } = renderPage({ experiments: [] });
		await waitFor(() =>
			expect(router.state.location.pathname).toBe("/agents/settings"),
		);
		expect(getPreferences).not.toHaveBeenCalled();
	});

	it("favorites a model and restores a favorite or hidden model", async () => {
		const { update } = renderPage({
			preferences: {
				[orgId]: [
					{ model_id: "gamma", preference: "favorite" },
					{ model_id: "alpha", preference: "hidden" },
				],
			},
		});
		const user = userEvent.setup();
		await user.click(
			await screen.findByRole("button", { name: "Favorite Beta" }),
		);
		await waitFor(() =>
			expect(update).toHaveBeenLastCalledWith(orgId, "beta", {
				preference: "favorite",
			}),
		);
		await user.click(screen.getByRole("button", { name: "Favorite Gamma" }));
		await waitFor(() =>
			expect(update).toHaveBeenLastCalledWith(orgId, "gamma", {
				preference: "default",
			}),
		);
		await user.click(screen.getByRole("button", { name: "Hide Alpha" }));
		await waitFor(() =>
			expect(update).toHaveBeenLastCalledWith(orgId, "alpha", {
				preference: "default",
			}),
		);
		expect(update).toHaveBeenCalledTimes(3);
	});

	it("hides a model and restores it from the saved state", async () => {
		const { update } = renderPage();
		const user = userEvent.setup();
		await user.click(await screen.findByRole("button", { name: "Hide Beta" }));
		await waitFor(() =>
			expect(update).toHaveBeenLastCalledWith(orgId, "beta", {
				preference: "hidden",
			}),
		);
		// The second click restores only if the saved list reached the cache.
		await user.click(screen.getByRole("button", { name: "Hide Beta" }));
		await waitFor(() =>
			expect(update).toHaveBeenLastCalledWith(orgId, "beta", {
				preference: "default",
			}),
		);
	});

	it("reads and writes the preferences of the selected organization", async () => {
		const { getPreferences, update } = renderPage({
			route: `/agents/settings/model-preferences?org=${MockOrganization2.name}`,
			preferences: {
				[orgId]: [{ model_id: "alpha", preference: "favorite" }],
			},
		});
		const user = userEvent.setup();
		await user.click(
			await screen.findByRole("button", { name: "Favorite Other org model" }),
		);
		await waitFor(() =>
			expect(update).toHaveBeenCalledWith(MockOrganization2.id, "other", {
				preference: "favorite",
			}),
		);
		expect(getPreferences).toHaveBeenCalledWith(
			MockOrganization2.id,
			expect.anything(),
		);
		expect(getPreferences).not.toHaveBeenCalledWith(orgId, expect.anything());
		expect(update).not.toHaveBeenCalledWith(
			orgId,
			expect.anything(),
			expect.anything(),
		);
	});

	it("switches the organization with the Organization control", async () => {
		const { getPreferences, router } = renderPage();
		const user = userEvent.setup();
		await user.click(
			await screen.findByRole("combobox", {
				name: `Organization: ${MockDefaultOrganization.display_name}`,
			}),
		);
		await user.click(
			await screen.findByRole("option", {
				name: new RegExp(MockOrganization2.display_name),
			}),
		);
		await waitFor(() =>
			expect(router.state.location.search).toBe(
				`?org=${MockOrganization2.name}`,
			),
		);
		await waitFor(() =>
			expect(getPreferences).toHaveBeenCalledWith(
				MockOrganization2.id,
				expect.anything(),
			),
		);
	});

	it("saves overlapping changes in click order in their organization", async () => {
		const { update } = renderPage();
		const save = update.getMockImplementation();
		let release: () => void = () => {};
		update.mockImplementationOnce(
			(...args) =>
				new Promise((resolve, reject) => {
					release = () => {
						save?.(...args).then(resolve, reject);
					};
				}),
		);
		const user = userEvent.setup();
		await user.click(
			await screen.findByRole("button", { name: "Favorite Beta" }),
		);
		await user.click(screen.getByRole("button", { name: "Hide Beta" }));
		expect(update).toHaveBeenCalledTimes(1);

		await user.click(
			screen.getByRole("combobox", {
				name: `Organization: ${MockDefaultOrganization.display_name}`,
			}),
		);
		await user.click(
			await screen.findByRole("option", {
				name: new RegExp(MockOrganization2.display_name),
			}),
		);
		expect(update).toHaveBeenCalledTimes(1);

		release();
		await waitFor(() => expect(update).toHaveBeenCalledTimes(2));
		expect(update.mock.calls).toEqual([
			[orgId, "beta", { preference: "favorite" }],
			[orgId, "beta", { preference: "hidden" }],
		]);
	});

	it("shows a toast and keeps the stored value when a save fails", async () => {
		const { update } = renderPage();
		update.mockRejectedValueOnce(new Error("boom"));
		const toastError = vi.spyOn(toast, "error");
		const user = userEvent.setup();
		await user.click(
			await screen.findByRole("button", { name: "Favorite Alpha" }),
		);
		await waitFor(() => expect(toastError).toHaveBeenCalled());
		// The stored value is unchanged, so the next click favorites again.
		await user.click(screen.getByRole("button", { name: "Favorite Alpha" }));
		await waitFor(() => expect(update).toHaveBeenCalledTimes(2));
		expect(update).toHaveBeenLastCalledWith(orgId, "alpha", {
			preference: "favorite",
		});
	});

	it("retries a failed load of the preferences", async () => {
		const { getPreferences, update } = renderPage();
		getPreferences.mockRejectedValueOnce(new Error("boom"));
		const user = userEvent.setup();
		await user.click(await screen.findByRole("button", { name: "Retry" }));
		await waitFor(() => expect(getPreferences).toHaveBeenCalledTimes(2));
		await user.click(
			await screen.findByRole("button", { name: "Favorite Alpha" }),
		);
		await waitFor(() =>
			expect(update).toHaveBeenCalledWith(orgId, "alpha", {
				preference: "favorite",
			}),
		);
	});
});
