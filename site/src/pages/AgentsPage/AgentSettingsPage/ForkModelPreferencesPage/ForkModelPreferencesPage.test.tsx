// This file is fork code: tests for the fork-model-preferences experiment's
// settings page.

import { screen, waitFor, within } from "@testing-library/react";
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

const model = (
	id: string,
	displayName: string,
	extra?: Partial<ChatModel>,
) => ({
	...MockChatModel,
	id,
	display_name: displayName,
	model: id,
	...extra,
});

const catalogFor = (organizationId: string, models: ChatModel[]) => ({
	models: models.map((m) => ({ ...m, organization_id: organizationId })),
	providers: [MockChatModelProviderDescriptor],
	unsupported_providers: [],
});

const defaultModels = [
	model("alpha", "Alpha"),
	model("beta", "Beta"),
	model("gamma", "Gamma"),
	model("off", "Disabled model", { enabled: false }),
];

type RenderPageOptions = {
	experiments?: Experiment[];
	preferences?: Record<string, ChatModelPreference[]>;
	models?: ChatModel[];
	route?: string;
};

const renderPage = ({
	experiments = ["fork-model-preferences"],
	preferences = {},
	models = defaultModels,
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
		.mockImplementation(async (organizationId) =>
			organizationId === MockOrganization2.id
				? catalogFor(organizationId, [model("other", "Other org model")])
				: catalogFor(organizationId, models),
		);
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

const rowNames = () =>
	screen
		.getAllByRole("row")
		.slice(1)
		.map((row) => within(row).getAllByRole("cell")[0].textContent);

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

	it("lists favorites first and leaves out disabled models", async () => {
		renderPage({
			preferences: {
				[MockDefaultOrganization.id]: [
					{ model_id: "gamma", preference: "favorite" },
					{ model_id: "alpha", preference: "hidden" },
				],
			},
		});
		await screen.findByRole("row", { name: /Gamma/ });
		expect(rowNames()).toEqual(["GammaOpenAI", "AlphaOpenAI", "BetaOpenAI"]);
		expect(
			screen.getByRole("button", { name: "Favorite Gamma" }),
		).toHaveAttribute("aria-pressed", "true");
		expect(screen.getByRole("button", { name: "Hide Alpha" })).toHaveAttribute(
			"aria-pressed",
			"true",
		);
		expect(
			within(screen.getByRole("row", { name: /Alpha/ })).getByText("Hidden"),
		).toBeInTheDocument();
		expect(screen.queryByText("Disabled model")).not.toBeInTheDocument();
	});

	it("hides a model and restores it", async () => {
		const { update } = renderPage();
		const user = userEvent.setup();
		const hide = await screen.findByRole("button", { name: "Hide Beta" });
		await user.click(hide);
		await waitFor(() =>
			expect(screen.getByRole("button", { name: "Hide Beta" })).toHaveAttribute(
				"aria-pressed",
				"true",
			),
		);
		expect(update).toHaveBeenLastCalledWith(
			MockDefaultOrganization.id,
			"beta",
			{
				preference: "hidden",
			},
		);

		await user.click(screen.getByRole("button", { name: "Hide Beta" }));
		await waitFor(() =>
			expect(screen.getByRole("button", { name: "Hide Beta" })).toHaveAttribute(
				"aria-pressed",
				"false",
			),
		);
		expect(update).toHaveBeenLastCalledWith(
			MockDefaultOrganization.id,
			"beta",
			{
				preference: "default",
			},
		);
	});

	it("reads and writes the preferences of the selected organization", async () => {
		const { getPreferences, update } = renderPage({
			route: `/agents/settings/model-preferences?org=${MockOrganization2.name}`,
			preferences: {
				[MockDefaultOrganization.id]: [
					{ model_id: "alpha", preference: "favorite" },
				],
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
		expect(getPreferences).not.toHaveBeenCalledWith(
			MockDefaultOrganization.id,
			expect.anything(),
		);
		expect(screen.queryByText("Alpha")).not.toBeInTheDocument();
	});

	it("shows a toast and keeps the stored value when a save fails", async () => {
		const { update } = renderPage();
		update.mockRejectedValue(new Error("boom"));
		const toastError = vi.spyOn(toast, "error");
		const user = userEvent.setup();
		await user.click(
			await screen.findByRole("button", { name: "Favorite Alpha" }),
		);
		await waitFor(() => expect(toastError).toHaveBeenCalled());
		expect(
			screen.getByRole("button", { name: "Favorite Alpha" }),
		).toHaveAttribute("aria-pressed", "false");
	});

	it("says so when the organization has no usable models", async () => {
		renderPage({
			models: [model("off", "Disabled model", { enabled: false })],
		});
		expect(
			await screen.findByText("No models are available in this organization."),
		).toBeInTheDocument();
	});
});
