import { screen } from "@testing-library/react";
import { QueryClientProvider } from "react-query";
import { createMemoryRouter, RouterProvider } from "react-router";
import { describe, expect, it } from "vitest";
import type { Experiment } from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import {
	createTestQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import { Tool } from "./Tool";

const renderSpawn = (
	result: Record<string, unknown>,
	experiments: Experiment[],
) => {
	const router = createMemoryRouter(
		[
			{
				path: "/",
				element: (
					<Tool
						name="spawn_agent"
						status="completed"
						args={{ type: "general", title: "Fix it", prompt: "Fix it." }}
						result={JSON.stringify(result)}
						isError={false}
						organizationId="organization-id"
						mcpServers={[]}
						subagentTitles={new Map()}
						subagentVariants={new Map()}
						shellToolDisplayMode="auto"
						codeDiffDisplayMode="auto"
					/>
				),
			},
		],
		{ initialEntries: ["/"] },
	);
	renderComponent(
		<QueryClientProvider client={createTestQueryClient()}>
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
				<RouterProvider router={router} />
			</DashboardContext.Provider>
		</QueryClientProvider>,
	);
};

const spawned = {
	chat_id: "6f1c2a4e-8b3d-4c5e-9f70-1a2b3c4d5e6f",
	status: "pending",
	title: "Fix it",
	type: "general",
	model: "Claude Opus",
	reasoning_effort: "high",
};

describe("ForkSubagentFields child model", () => {
	it("shows the child's model and effort", () => {
		renderSpawn(spawned, ["fork-child-defaults"]);
		expect(
			screen.getByText("Model: Claude Opus · Effort: high"),
		).toBeInTheDocument();
	});

	it("shows only the model when the result has no effort", () => {
		const { reasoning_effort: _, ...withoutEffort } = spawned;
		renderSpawn(withoutEffort, ["fork-child-defaults"]);
		expect(screen.getByText("Model: Claude Opus")).toBeInTheDocument();
		expect(screen.queryByText(/Effort:/)).not.toBeInTheDocument();
	});

	it("shows neither with the experiment off", () => {
		renderSpawn(spawned, []);
		expect(screen.queryByText(/Model:/)).not.toBeInTheDocument();
	});
});
