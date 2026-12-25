import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { useInfiniteQuery, useQuery } from "react-query";
import { Link, Outlet } from "react-router";
import { describe, expect, it, vi } from "vitest";
import { infiniteChats, mcpServerConfigs } from "#/api/queries/chats";
import { workspaces as workspacesQuery } from "#/api/queries/workspaces";
import type { ForkDashboardGuideID } from "#/api/typesGenerated";
import {
	DropdownMenu,
	DropdownMenuContent,
	DropdownMenuTrigger,
} from "#/components/DropdownMenu/DropdownMenu";
import { UserSidebarFooter } from "#/pages/AgentsPage/components/ChatsSidebar/chats/UserSidebarFooter";
import AddMCPServerPageView from "#/pages/AISettingsPage/MCPServersPage/AddMCPServerPage/AddMCPServerPageView";
import MCPServersPageView from "#/pages/AISettingsPage/MCPServersPage/MCPServersPageView";
import { MockChat, MockMCPServerConfig } from "#/testHelpers/chatEntities";
import {
	MockDefaultOrganization,
	MockOrganization2,
	MockPermissions,
	MockTemplate,
	MockUserOwner,
	MockWorkspace,
} from "#/testHelpers/entities";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import { ForkDashboardGuideMenuItem } from "./ForkDashboardGuide";
import { forkDashboardGuideServerURL } from "./ForkDashboardGuideAction";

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

/** Mounts the lists that show the resources the guide creates. */
const ResourceLists: React.FC = () => {
	useQuery(workspacesQuery());
	useQuery(mcpServerConfigs(MockDefaultOrganization.id));
	useInfiniteQuery(infiniteChats());
	return <h1>Home</h1>;
};

const setup = ({
	guideId,
	home = <h1>Home</h1>,
	workspaces = workspacesPage,
	confirmStatus = 204,
	pending,
	route = "/",
}: {
	guideId?: ForkDashboardGuideID;
	home?: React.ReactNode;
	workspaces?: React.ReactNode;
	confirmStatus?: number;
	pending?: Promise<void>;
	route?: string;
} = {}) => {
	const requests: { organizationId: unknown; body: unknown }[] = [];
	// The confirmations and actions the guide sent, in order.
	const actions: { path: string; body: unknown }[] = [];
	const record = async (request: Request) => {
		actions.push({
			path: new URL(request.url).pathname,
			body: await request.json(),
		});
	};
	server.use(
		http.post(
			"/api/v2/chats/fork/organizations/:organizationId/dashboard-guide/confirm",
			async ({ request }) => {
				await record(request);
				return confirmStatus === 204
					? new HttpResponse(null, { status: 204 })
					: HttpResponse.json({ message: "Forbidden." }, { status: 403 });
			},
		),
		http.post("/api/v2/users/me/workspaces", async ({ request }) => {
			await record(request);
			return HttpResponse.json(MockWorkspace);
		}),
		http.post("/api/v2/chats", async ({ request }) => {
			await record(request);
			return HttpResponse.json(MockChat);
		}),
		http.post(
			"/api/v2/organizations/:organizationId/mcp-servers",
			async ({ request }) => {
				await record(request);
				return HttpResponse.json(MockMCPServerConfig);
			},
		),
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
				await pending;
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
			<DropdownMenu>
				<DropdownMenuTrigger>User menu</DropdownMenuTrigger>
				<DropdownMenuContent>
					<ForkDashboardGuideMenuItem />
				</DropdownMenuContent>
			</DropdownMenu>
			<Outlet />
		</>,
		{
			route,
			children: [
				{ index: true, element: home },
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
			extraRoutes: [
				{
					path: "/agents",
					element: (
						<>
							<UserSidebarFooter />
							<textarea
								aria-label="Chat message"
								data-fork-dashboard-guide="chat-message"
							/>
						</>
					),
				},
			],
		},
	);
	return { requests, actions, router };
};

/** Makes the user a member of a second organization. */
const withTwoOrganizations = () =>
	server.use(
		http.get("/api/v2/organizations", () =>
			HttpResponse.json([MockDefaultOrganization, MockOrganization2]),
		),
		http.get("/api/v2/users/me", () =>
			HttpResponse.json({
				...MockUserOwner,
				organization_ids: [MockDefaultOrganization.id, MockOrganization2.id],
			}),
		),
	);

const openGuide = async (
	user: ReturnType<typeof userEvent.setup>,
	menu: string | RegExp = "User menu",
) => {
	await user.click(await screen.findByRole("button", { name: menu }));
	await user.click(
		await screen.findByRole("menuitem", { name: "Dashboard guide" }),
	);
	await waitFor(() =>
		expect(screen.getByLabelText("How do I...")).toHaveFocus(),
	);
};

const askQuestion = async (
	question: string,
	menu: string | RegExp = "User menu",
) => {
	const user = userEvent.setup();
	await openGuide(user, menu);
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

	it.each([
		["/", "User menu"],
		["/agents", /Account menu/],
	])("from %s, shows the chat box on Agents", async (route, menu) => {
		const { router } = setup({ guideId: "start_chat", route });
		const user = await askQuestion("How do I start a chat?", menu);
		await user.click(await screen.findByRole("button", { name: "Show me" }));

		expect(router.state.location.pathname).toBe("/agents");
		await waitFor(() =>
			expect(screen.getByLabelText("Chat message")).toHaveFocus(),
		);
	});

	it("keeps the panel when it leaves Agents", async () => {
		const { router } = setup({ guideId: "create_workspace", route: "/agents" });
		const user = await askQuestion(
			"How do I create a workspace?",
			/Account menu/,
		);
		await user.click(await screen.findByRole("button", { name: "Show me" }));

		expect(router.state.location.pathname).toBe("/workspaces");
		const target = await screen.findByRole("link", { name: "New workspace" });
		await waitFor(() => expect(target).toHaveFocus());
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

	it.each([
		["/", "User menu"],
		["/agents", /Account menu/],
	])(
		"on %s, takes focus from the menu and returns it on Escape",
		async (route, menu) => {
			setup({ route });
			const user = userEvent.setup();
			await openGuide(user, menu);

			await user.keyboard("{Escape}");

			expect(screen.getByRole("button", { name: menu })).toHaveFocus();
		},
	);

	it("sends one question while one is pending", async () => {
		let release: () => void = () => {};
		const { requests } = setup({
			pending: new Promise<void>((resolve) => {
				release = resolve;
			}),
		});
		const user = userEvent.setup();
		await openGuide(user);
		await user.type(screen.getByLabelText("How do I..."), "How do I start?");
		const ask = screen.getByRole("button", { name: "Ask" });
		await user.click(ask);
		await user.click(ask);
		await user.keyboard("{Enter}");
		release();

		await screen.findByText("Synthetic answer.");
		expect(requests).toEqual([
			{
				organizationId: MockDefaultOrganization.id,
				body: { question: "How do I start?" },
			},
		]);
	});

	const confirmPath = `/api/v2/chats/fork/organizations/${MockDefaultOrganization.id}/dashboard-guide/confirm`;

	const actionCases: {
		guideId: ForkDashboardGuideID;
		fill: (user: ReturnType<typeof userEvent.setup>) => Promise<void>;
		confirm: unknown;
		action: { path: string; body: unknown };
		/** The list that shows the new resource. */
		listPath: string;
	}[] = [
		{
			guideId: "create_workspace",
			fill: async (user) => {
				await user.click(
					await screen.findByRole("radio", {
						name: "Test Template (test-template)",
					}),
				);
				await user.type(
					screen.getByLabelText("New workspace name"),
					"synthetic",
				);
			},
			confirm: {
				guide_id: "create_workspace",
				template_id: "test-template",
				name: "synthetic",
			},
			action: {
				path: "/api/v2/users/me/workspaces",
				body: { template_id: "test-template", name: "synthetic" },
			},
			listPath: "/api/v2/workspaces",
		},
		{
			guideId: "start_chat",
			fill: async (user) => {
				await user.type(screen.getByLabelText("Message"), "Synthetic message");
			},
			confirm: { guide_id: "start_chat" },
			action: {
				path: "/api/v2/chats",
				body: {
					organization_id: MockDefaultOrganization.id,
					content: [{ type: "text", text: "Synthetic message" }],
					client_type: "ui",
				},
			},
			listPath: "/api/v2/chats",
		},
		{
			guideId: "add_mcp_server",
			fill: async (user) => {
				await user.type(screen.getByLabelText("Server name"), "Synthetic MCP");
				await user.type(
					screen.getByLabelText("Server origin"),
					"https://mcp.example.com:8443",
				);
				await user.click(screen.getByRole("radio", { name: "/sse (sse)" }));
			},
			confirm: {
				guide_id: "add_mcp_server",
				name: "Synthetic MCP",
				url: "https://mcp.example.com:8443/sse",
			},
			action: {
				path: `/api/v2/organizations/${MockDefaultOrganization.id}/mcp-servers`,
				body: expect.objectContaining({
					display_name: "Synthetic MCP",
					slug: "synthetic-mcp",
					url: "https://mcp.example.com:8443/sse",
					transport: "sse",
					auth_type: "none",
					availability: "default_off",
					enabled: true,
				}),
			},
			listPath: `/api/v2/organizations/${MockDefaultOrganization.id}/mcp-servers`,
		},
	];

	it.each(actionCases)(
		"confirms $guideId, then takes it once with the same target",
		async ({ guideId, fill, confirm, action }) => {
			const { actions } = setup({ guideId });
			const user = await askQuestion("How do I do this?");
			await screen.findByRole("button", { name: "Show me" });
			await fill(user);
			const review = screen.getByRole("button", { name: "Review" });
			await user.click(review);
			await user.click(await screen.findByRole("button", { name: "Confirm" }));

			await waitFor(() => expect(review).toHaveFocus());
			expect(actions).toEqual([{ path: confirmPath, body: confirm }, action]);
		},
	);

	it.each(actionCases)(
		"refreshes the mounted list after it takes $guideId",
		async ({ guideId, fill, listPath }) => {
			const listed: string[] = [];
			const list = (path: string, body: object) =>
				http.get(path, ({ request }) => {
					listed.push(new URL(request.url).pathname);
					return HttpResponse.json(body);
				});
			server.use(
				list("/api/v2/workspaces", { workspaces: [], count: 0 }),
				list("/api/v2/chats", []),
				list("/api/v2/organizations/:organizationId/mcp-servers", []),
			);
			setup({ guideId, home: <ResourceLists /> });
			const user = await askQuestion("How do I do this?");
			await screen.findByRole("button", { name: "Show me" });
			await waitFor(() =>
				expect(listed.filter((p) => p === listPath)).toHaveLength(1),
			);
			await fill(user);
			await user.click(screen.getByRole("button", { name: "Review" }));
			await user.click(await screen.findByRole("button", { name: "Confirm" }));

			await waitFor(() =>
				expect(listed.filter((p) => p === listPath)).toHaveLength(2),
			);
		},
	);

	it.each(actionCases)(
		"sends nothing for a $guideId answer until the user confirms",
		async ({ guideId, fill }) => {
			const { requests, actions } = setup({ guideId });
			const user = await askQuestion("How do I do this?");
			await screen.findByRole("button", { name: "Show me" });
			expect(requests).toHaveLength(1);
			expect(actions).toEqual([]);

			// Filling the form and opening the review send nothing either.
			await fill(user);
			await user.click(screen.getByRole("button", { name: "Review" }));
			await screen.findByRole("button", { name: "Confirm" });
			expect(actions).toEqual([]);
		},
	);

	it("sends nothing on cancel, and only the target the user confirmed", async () => {
		const { actions } = setup({ guideId: "start_chat" });
		const user = await askQuestion("How do I start a chat?");
		const message = await screen.findByLabelText("Message");
		const review = screen.getByRole("button", { name: "Review" });
		await user.type(message, "First");

		// Escape closes the dialog, not the panel.
		await user.click(review);
		await screen.findByRole("button", { name: "Confirm" });
		await user.keyboard("{Escape}");
		await waitFor(() => expect(review).toHaveFocus());

		await user.click(review);
		await user.click(await screen.findByRole("button", { name: "Cancel" }));
		await waitFor(() => expect(review).toHaveFocus());
		expect(actions).toEqual([]);

		await user.clear(message);
		await user.type(message, "Second");
		await user.click(review);
		await user.click(await screen.findByRole("button", { name: "Confirm" }));
		await waitFor(() => expect(review).toHaveFocus());
		expect(actions.map((a) => a.body)).toEqual([
			{ guide_id: "start_chat" },
			{
				organization_id: MockDefaultOrganization.id,
				content: [{ type: "text", text: "Second" }],
				client_type: "ui",
			},
		]);
	});

	it("confirms and acts in the organization the user reviewed", async () => {
		// Two templates share a display name, so only the unique name tells them apart.
		const org2Template = {
			...MockTemplate,
			id: "org-2-template",
			name: "other-template",
			organization_id: MockOrganization2.id,
		};
		withTwoOrganizations();
		server.use(
			http.get("/api/v2/templates", ({ request }) =>
				HttpResponse.json(
					new URL(request.url).searchParams
						.get("q")
						?.includes(`organization:${MockOrganization2.id}`)
						? [
								{ ...MockTemplate, organization_id: MockOrganization2.id },
								org2Template,
							]
						: [MockTemplate],
				),
			),
		);
		const { actions } = setup({ guideId: "create_workspace" });
		const user = await askQuestion("How do I create a workspace?");
		// A template picked in one organization is dropped when the user
		// switches to another one.
		await user.click(
			await screen.findByRole("radio", {
				name: "Test Template (test-template)",
			}),
		);
		await user.type(screen.getByLabelText("New workspace name"), "synthetic");
		const review = screen.getByRole("button", { name: "Review" });
		await user.click(
			screen.getByRole("radio", {
				name: "My Organization 2 (my-organization-2)",
			}),
		);
		// Neither the button nor the Enter key reaches the review step while
		// the old template is no longer selected.
		await user.click(review);
		await user.type(screen.getByLabelText("New workspace name"), "{Enter}");
		expect(actions).toEqual([]);

		await user.click(
			await screen.findByRole("radio", {
				name: "Test Template (other-template)",
			}),
		);
		await user.click(review);
		await user.click(await screen.findByRole("button", { name: "Confirm" }));

		await waitFor(() => expect(review).toHaveFocus());
		expect(actions).toEqual([
			{
				path: `/api/v2/chats/fork/organizations/${MockOrganization2.id}/dashboard-guide/confirm`,
				body: {
					guide_id: "create_workspace",
					template_id: org2Template.id,
					name: "synthetic",
				},
			},
			{
				path: "/api/v2/users/me/workspaces",
				body: { template_id: org2Template.id, name: "synthetic" },
			},
		]);
	});

	it("sends a multiline chat message as the user wrote it", async () => {
		const { actions } = setup({ guideId: "start_chat" });
		const user = await askQuestion("How do I start a chat?");
		await user.type(
			await screen.findByLabelText("Message"),
			"Line one{Enter}  indented line",
		);
		const review = screen.getByRole("button", { name: "Review" });
		await user.click(review);
		await user.click(await screen.findByRole("button", { name: "Confirm" }));

		await waitFor(() => expect(review).toHaveFocus());
		expect(actions[1].body).toEqual({
			organization_id: MockDefaultOrganization.id,
			content: [{ type: "text", text: "Line one\n  indented line" }],
			client_type: "ui",
		});
	});

	it("takes no action when the confirmation is denied", async () => {
		const { actions } = setup({ guideId: "start_chat", confirmStatus: 403 });
		const user = await askQuestion("How do I start a chat?");
		await user.type(await screen.findByLabelText("Message"), "Synthetic");
		const review = screen.getByRole("button", { name: "Review" });
		await user.click(review);
		await user.click(await screen.findByRole("button", { name: "Confirm" }));

		await waitFor(() => expect(review).toHaveFocus());
		expect(actions.map((a) => a.path)).toEqual([confirmPath]);
	});

	it("sends nothing for an MCP server with a secret-bearing origin", async () => {
		const { actions } = setup({ guideId: "add_mcp_server" });
		const user = await askQuestion("How do I add an MCP server?");
		await user.type(await screen.findByLabelText("Server name"), "Synthetic");
		const origin = screen.getByLabelText("Server origin");
		await user.type(origin, "https://user:secret@mcp.example.com");
		const review = screen.getByRole("button", { name: "Review" });

		// Neither the button nor Enter in the field opens a review.
		await user.click(review);
		await user.type(origin, "{Enter}");
		expect(actions).toEqual([]);
	});

	it("adds an MCP server whose name has no ASCII letters under its host's slug", async () => {
		const { actions } = setup({ guideId: "add_mcp_server" });
		const user = await askQuestion("How do I add an MCP server?");
		await user.type(await screen.findByLabelText("Server name"), "工具");
		await user.type(
			screen.getByLabelText("Server origin"),
			"https://mcp.example.com",
		);
		const review = screen.getByRole("button", { name: "Review" });
		await user.click(review);
		await user.click(await screen.findByRole("button", { name: "Confirm" }));

		await waitFor(() => expect(review).toHaveFocus());
		expect(actions[1].body).toEqual(
			expect.objectContaining({
				display_name: "工具",
				slug: "mcp-example-com",
			}),
		);
	});

	it("opens the MCP servers of the organization it added the server to", async () => {
		withTwoOrganizations();
		const { actions, router } = setup({ guideId: "add_mcp_server" });
		const user = await askQuestion("How do I add an MCP server?");
		await user.click(
			await screen.findByRole("radio", {
				name: "My Organization 2 (my-organization-2)",
			}),
		);
		await user.type(screen.getByLabelText("Server name"), "Synthetic MCP");
		await user.type(
			screen.getByLabelText("Server origin"),
			"https://mcp.example.com",
		);
		await user.click(screen.getByRole("button", { name: "Review" }));
		await user.click(await screen.findByRole("button", { name: "Confirm" }));
		await user.click(
			await screen.findByRole("link", { name: "Open MCP servers" }),
		);

		await waitFor(() =>
			expect(router.state.location.pathname).toBe("/ai/settings/mcp-servers"),
		);
		expect(router.state.location.search).toBe(`?org=${MockOrganization2.name}`);
		expect(actions.map((a) => a.path)).toEqual([
			`/api/v2/chats/fork/organizations/${MockOrganization2.id}/dashboard-guide/confirm`,
			`/api/v2/organizations/${MockOrganization2.id}/mcp-servers`,
		]);
	});
});

describe("forkDashboardGuideServerURL", () => {
	it.each([
		["https://mcp.example.com", "https://mcp.example.com/mcp"],
		[" https://mcp.example.com/ ", "https://mcp.example.com/mcp"],
		["http://127.0.0.1:8080", "http://127.0.0.1:8080/mcp"],
		["https://user:secret@mcp.example.com", undefined],
		["https://token@mcp.example.com", undefined],
		["https://mcp.example.com/mcp", undefined],
		["https://mcp.example.com/%2F", undefined],
		["https://mcp.example.com?token=secret", undefined],
		["https://mcp.example.com/?", undefined],
		["https://mcp.example.com#secret", undefined],
		["ftp://mcp.example.com", undefined],
		["mcp.example.com", undefined],
	])("maps %j to %j", (origin, want) => {
		expect(forkDashboardGuideServerURL(origin, "/mcp")).toBe(want);
	});
});
