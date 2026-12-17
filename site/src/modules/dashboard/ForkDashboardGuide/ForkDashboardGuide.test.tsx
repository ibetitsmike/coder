import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { Link, Outlet } from "react-router";
import { describe, expect, it, vi } from "vitest";
import type { ForkDashboardGuideID } from "#/api/typesGenerated";
import AddMCPServerPageView from "#/pages/AISettingsPage/MCPServersPage/AddMCPServerPage/AddMCPServerPageView";
import MCPServersPageView from "#/pages/AISettingsPage/MCPServersPage/MCPServersPageView";
import {
	MockDefaultOrganization,
	MockPermissions,
} from "#/testHelpers/entities";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import { ForkDashboardGuideTriggerSlot } from "./ForkDashboardGuide";

const workspacesPage = (
	<>
		{/* A decoy with the same name comes first. */}
		<button type="button">New workspace</button>
		<Link
			data-fork-dashboard-guide="new-workspace"
			to="/templates/default/docker/workspace"
		>
			New workspace
		</Link>
	</>
);

const setup = ({
	guideId,
	workspaces = workspacesPage,
}: {
	guideId?: ForkDashboardGuideID;
	workspaces?: React.ReactNode;
} = {}) => {
	const requests: { organizationId: unknown; body: unknown }[] = [];
	server.use(
		http.get("/api/v2/experiments", () =>
			HttpResponse.json(["fork-dashboard-guide"]),
		),
		http.post(
			"/api/v2/chats/fork/organizations/:organizationId/dashboard-guide/ask",
			async ({ params, request }) => {
				requests.push({
					organizationId: params.organizationId,
					body: await request.json(),
				});
				return HttpResponse.json({
					answer: "Synthetic answer.",
					guide_id: guideId,
				});
			},
		),
	);
	// RequireAuth mounts the guide. The first route stands in for the
	// dashboard layout, and Agents sits outside it, as in router.tsx.
	const { router } = renderWithAuth(
		<>
			<ForkDashboardGuideTriggerSlot />
			<Outlet />
		</>,
		{
			children: [
				{ index: true, element: <h1>Home</h1> },
				{
					path: "workspaces",
					element: workspaces,
				},
				{
					path: "templates/:organization/:template/workspace",
					element: (
						<input
							aria-label="Workspace name"
							data-fork-dashboard-guide="workspace-name"
						/>
					),
				},
				{
					path: "ai/settings/mcp-servers",
					element: (
						<MCPServersPageView
							isLoading={false}
							error={null}
							servers={[]}
							organizations={[MockDefaultOrganization]}
							organization={MockDefaultOrganization}
							addOrganization={MockDefaultOrganization}
							addOrganizations={[MockDefaultOrganization]}
							canOpenServer
							onSelectOrganization={vi.fn()}
						/>
					),
				},
				{
					path: "ai/settings/mcp-servers/add",
					element: (
						<AddMCPServerPageView
							isSaving={false}
							canCreate
							canViewServerList
							canSelectUserOIDC={false}
							organizations={[MockDefaultOrganization]}
							organization={MockDefaultOrganization}
							onSelectOrganization={vi.fn()}
							onCreateServer={vi.fn()}
							onCancel={vi.fn()}
						/>
					),
				},
			],
			extraRoutes: [{ path: "/agents", element: <h1>Agents</h1> }],
		},
	);
	return { requests, router };
};

const askQuestion = async (question: string, user = userEvent.setup()) => {
	await user.click(
		await screen.findByRole("button", { name: "Dashboard guide" }),
	);
	await user.type(screen.getByLabelText("How do I..."), question);
	await user.click(screen.getByRole("button", { name: "Ask" }));
	return user;
};

describe("ForkDashboardGuide", () => {
	it("asks the default organization with the trimmed question", async () => {
		const { requests } = setup();
		await askQuestion("  How do I create a workspace?  ");

		await screen.findByText("Synthetic answer.");
		expect(requests).toEqual([
			{
				organizationId: MockDefaultOrganization.id,
				body: { question: "How do I create a workspace?" },
			},
		]);
	});

	it("focuses the marked control, not a decoy, and follows the user to the next step", async () => {
		const { router } = setup({ guideId: "create_workspace" });
		const user = await askQuestion("How do I create a workspace?");
		await user.click(await screen.findByRole("button", { name: "Show me" }));

		expect(router.state.location.pathname).toBe("/workspaces");
		const target = await screen.findByRole("link", { name: "New workspace" });
		await waitFor(() => expect(target).toHaveFocus());

		await user.click(target);
		await waitFor(() =>
			expect(screen.getByLabelText("Workspace name")).toHaveFocus(),
		);
	});

	it("follows the MCP list to the add form and never moves back", async () => {
		const { router } = setup({ guideId: "add_mcp_server" });
		const user = await askQuestion("How do I add an MCP server?");
		const showMe = await screen.findByRole("button", { name: "Show me" });
		await user.click(showMe);

		expect(router.state.location.pathname).toBe("/ai/settings/mcp-servers");
		// The header button is marked, and the empty state repeats it unmarked.
		const [headerButton] = await screen.findAllByRole("button", {
			name: "Add server",
		});
		await waitFor(() => expect(headerButton).toHaveFocus());

		await user.click(headerButton);
		expect(router.state.location.pathname).toBe("/ai/settings/mcp-servers/add");
		const displayName = await screen.findByLabelText(/Display name/);
		await waitFor(() => expect(displayName).toHaveFocus());

		await user.click(showMe);
		expect(router.state.location.pathname).toBe("/ai/settings/mcp-servers/add");
		await waitFor(() => expect(displayName).toHaveFocus());
	});

	it.each([
		[
			"disabled",
			<button
				key="c"
				type="button"
				aria-disabled="true"
				data-fork-dashboard-guide="new-workspace"
			>
				New workspace
			</button>,
		],
		[
			"hidden",
			<div key="c" aria-hidden="true">
				<button type="button" data-fork-dashboard-guide="new-workspace">
					New workspace
				</button>
			</div>,
		],
		[
			"read-only",
			<input
				key="c"
				aria-label="New workspace"
				readOnly
				data-fork-dashboard-guide="new-workspace"
			/>,
		],
	])("does not focus a %s control", async (_, workspaces) => {
		const { router } = setup({ guideId: "create_workspace", workspaces });
		const user = await askQuestion("How do I create a workspace?");
		const showMe = await screen.findByRole("button", { name: "Show me" });
		await user.click(showMe);

		await waitFor(() =>
			expect(router.state.location.pathname).toBe("/workspaces"),
		);
		expect(showMe).toHaveFocus();
	});

	it("keeps the panel on a page outside the dashboard layout", async () => {
		const { router } = setup({ guideId: "start_chat" });
		const user = await askQuestion("How do I start a chat?");
		await user.click(await screen.findByRole("button", { name: "Show me" }));

		expect(router.state.location.pathname).toBe("/agents");
		expect(screen.getByRole("button", { name: "Show me" })).toHaveFocus();
	});

	it("stays on the page when the control is denied", async () => {
		server.use(
			http.post("/api/v2/authcheck", () =>
				HttpResponse.json({ ...MockPermissions, createWorkspace: false }),
			),
		);
		const { router } = setup({ guideId: "create_workspace" });
		const user = await askQuestion("How do I create a workspace?");
		await user.click(await screen.findByRole("button", { name: "Show me" }));

		expect(router.state.location.pathname).toBe("/");
	});

	it("closes on Escape and returns focus to the trigger", async () => {
		setup();
		const user = userEvent.setup();
		const trigger = await screen.findByRole("button", {
			name: "Dashboard guide",
		});
		await user.click(trigger);
		expect(screen.getByLabelText("How do I...")).toHaveFocus();

		await user.keyboard("{Escape}");

		expect(trigger).toHaveFocus();
	});
});
