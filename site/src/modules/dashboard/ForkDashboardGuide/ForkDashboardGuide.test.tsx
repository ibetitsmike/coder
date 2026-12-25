import {
	act,
	fireEvent,
	screen,
	waitFor,
	within,
} from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { useInfiniteQuery } from "react-query";
import { Link, Outlet } from "react-router";
import { describe, expect, it, vi } from "vitest";
import { infiniteChats } from "#/api/queries/chats";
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

type Respond = () => Response | Promise<Response>;

/** A template of the second organization. */
const MockTemplate2 = {
	...MockTemplate,
	id: "test-template-2",
	name: "test-template-2",
	display_name: "",
	organization_id: MockOrganization2.id,
	organization_name: MockOrganization2.name,
};

const setup = ({
	guideId,
	answer = "Synthetic answer.",
	experiments = ["fork-dashboard-guide"],
	home = <h1>Home</h1>,
	workspaces = workspacesPage,
	confirm = () => new HttpResponse(null, { status: 204 }),
	chat = () => HttpResponse.json(MockChat),
	workspace = () => HttpResponse.json(MockWorkspace),
	mcpServer = () => HttpResponse.json(MockMCPServerConfig),
	pending,
	route = "/",
}: {
	guideId?: ForkDashboardGuideID;
	answer?: string;
	experiments?: string[];
	home?: React.ReactNode;
	workspaces?: React.ReactNode;
	confirm?: Respond;
	chat?: Respond;
	workspace?: Respond;
	mcpServer?: Respond;
	pending?: Promise<void>;
	route?: string;
} = {}) => {
	const requests: { organizationId: unknown; body: unknown }[] = [];
	// The confirmations and actions the guide sent, in order.
	const actions: { path: string; body: unknown }[] = [];
	const record =
		(respond: Respond) =>
		async ({ request }: { request: Request }) => {
			actions.push({
				path: new URL(request.url).pathname,
				body: await request.json(),
			});
			return respond();
		};
	server.use(
		http.post(
			"/api/v2/chats/fork/organizations/:organizationId/dashboard-guide/confirm",
			record(confirm),
		),
		http.post("/api/v2/chats", record(chat)),
		http.post("/api/v2/users/me/workspaces", record(workspace)),
		http.post(
			"/api/v2/organizations/:organizationId/mcp-servers",
			record(mcpServer),
		),
		// The server filters by organization, so the panel must too.
		http.get("/api/v2/templates", () =>
			HttpResponse.json([MockTemplate, MockTemplate2]),
		),
		http.get("/api/v2/experiments", () => HttpResponse.json(experiments)),
		http.post(
			"/api/v2/chats/fork/organizations/:organizationId/dashboard-guide/ask",
			async ({ params, request }) => {
				requests.push({
					organizationId: params.organizationId,
					body: await request.json(),
				});
				await pending;
				return HttpResponse.json({
					answer,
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
						<main>
							<input
								aria-label="Workspace name"
								data-fork-dashboard-guide="workspace-name"
							/>
						</main>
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
		// The panel has its own Workspace name field, so look in the page.
		await waitFor(() =>
			expect(
				within(screen.getByRole("main")).getByRole("textbox", {
					name: "Workspace name",
				}),
			).toHaveFocus(),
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

	it("renders nothing with the experiment off", async () => {
		setup({ guideId: "start_chat", experiments: [] });
		const user = userEvent.setup();
		await user.click(await screen.findByRole("button", { name: "User menu" }));
		await screen.findByRole("menu");
		expect(
			screen.queryByRole("menuitem", { name: "Dashboard guide" }),
		).not.toBeInTheDocument();
		act(() => {
			window.dispatchEvent(new CustomEvent("fork-dashboard-guide-open"));
		});
		expect(screen.queryByLabelText("How do I...")).not.toBeInTheDocument();
	});
});

type User = ReturnType<typeof userEvent.setup>;

describe("ForkDashboardGuide actions", () => {
	const confirmPath = (organizationId = MockDefaultOrganization.id) =>
		`/api/v2/chats/fork/organizations/${organizationId}/dashboard-guide/confirm`;
	const chatBody = (
		text: string,
		organizationId = MockDefaultOrganization.id,
	) => ({
		organization_id: organizationId,
		content: [{ type: "text", text }],
		client_type: "ui",
	});
	const workspacesPath = "/api/v2/users/me/workspaces";
	const serversPath = (organizationId = MockDefaultOrganization.id) =>
		`/api/v2/organizations/${organizationId}/mcp-servers`;
	const ChatList: React.FC = () => {
		useInfiniteQuery(infiniteChats());
		return <h1>Home</h1>;
	};

	const writeMessage = (message: string) => async (user: User) => {
		await user.click(screen.getByLabelText("Message"));
		await user.paste(message);
	};
	const chooseWorkspace =
		(name: string, template = "Test Template (test-template)") =>
		async (user: User) => {
			await user.click(await screen.findByRole("radio", { name: template }));
			await user.click(screen.getByLabelText("Workspace name"));
			await user.paste(name);
		};
	const typeServer =
		(name: string, origin = "https://mcp.example.com") =>
		async (user: User) => {
			await user.click(screen.getByLabelText("Server name"));
			await user.paste(name);
			await user.click(screen.getByLabelText("Server origin"));
			await user.paste(origin);
		};

	/** What the rules both actions share need to know about each one. */
	const kinds = {
		start_chat: {
			field: "Message",
			fill: writeMessage("Once"),
			path: "/api/v2/chats",
			check: "Check your chats",
			list: "/agents",
		},
		create_workspace: {
			field: "Workspace name",
			fill: chooseWorkspace("once"),
			path: workspacesPath,
			check: "Check your workspaces",
			list: "/workspaces",
		},
		add_mcp_server: {
			field: "Server name",
			fill: typeServer("Once"),
			path: serversPath(),
			check: "Check the MCP servers",
			list: `/ai/settings/mcp-servers?org=${MockDefaultOrganization.name}`,
		},
	} as const;
	/** Runs each row once for each action. */
	const forEachKind = <R extends unknown[]>(rows: R[]) =>
		(["start_chat", "create_workspace", "add_mcp_server"] as const).flatMap(
			(guideId) =>
				rows.map((row): [keyof typeof kinds, ...R] => [guideId, ...row]),
		);

	/** Asks the guide, picks the organization, fills the form, and opens the review. */
	const review = async (
		fill: (user: User) => Promise<void>,
		organization?: string,
	) => {
		const user = await askQuestion("How do I do it?");
		const button = await screen.findByRole("button", { name: "Review" });
		if (organization) {
			await user.click(screen.getByRole("radio", { name: organization }));
		}
		await fill(user);
		await user.click(button);
		const dialog = await screen.findByRole("dialog");
		const confirm = within(dialog).getByRole("button", { name: "Confirm" });
		return { user, button, dialog, confirm };
	};

	// The review must show the exact target the user confirms.
	const texts = (dialog: HTMLElement, role: "term" | "definition") =>
		within(dialog)
			.getAllByRole(role)
			.map((el) => el.textContent);

	it("shows the organization and the whole message, then starts one chat", async () => {
		const { actions } = setup({ guideId: "start_chat" });
		const message = `Line one\n  indented line ${"x".repeat(2000)}`;
		const { user, button, dialog, confirm } = await review(
			writeMessage(`  ${message}\n`),
		);

		expect(texts(dialog, "term")).toEqual(["Organization", "Message"]);
		expect(texts(dialog, "definition")).toEqual([
			"My Organization (my-organization)",
			message,
		]);
		expect(actions).toEqual([]);

		await user.click(confirm);
		await waitFor(() => expect(button).toHaveFocus());
		expect(actions).toEqual([
			{ path: confirmPath(), body: { guide_id: "start_chat" } },
			{ path: "/api/v2/chats", body: chatBody(message) },
		]);
		expect(screen.getByRole("link", { name: "Open the chat" })).toHaveAttribute(
			"href",
			`/agents/${MockChat.id}`,
		);
	});

	it("confirms and sends the reviewed target, not a later edit", async () => {
		withTwoOrganizations();
		const { actions } = setup({ guideId: "start_chat" });
		const { user, button, dialog, confirm } = await review(
			writeMessage("Reviewed"),
			"My Organization 2 (my-organization-2)",
		);
		fireEvent.change(screen.getByLabelText("Message"), {
			target: { value: "Edited" },
		});
		expect(within(dialog).getByText("Reviewed")).toBeInTheDocument();

		await user.click(confirm);
		await waitFor(() => expect(button).toHaveFocus());
		expect(actions).toEqual([
			{
				path: confirmPath(MockOrganization2.id),
				body: { guide_id: "start_chat" },
			},
			{
				path: "/api/v2/chats",
				body: chatBody("Reviewed", MockOrganization2.id),
			},
		]);
	});

	it("refreshes a mounted chat list after it starts the chat", async () => {
		let listed = 0;
		server.use(
			http.get("/api/v2/chats", () => {
				listed++;
				return HttpResponse.json([]);
			}),
		);
		setup({ guideId: "start_chat", home: <ChatList /> });
		const { user, confirm } = await review(writeMessage("Synthetic"));
		expect(listed).toBe(1);
		await user.click(confirm);
		await waitFor(() => expect(listed).toBe(2));
	});

	const presses: [
		string,
		(user: User, confirm: HTMLElement) => Promise<void>,
	][] = [
		["a double click", (user, confirm) => user.dblClick(confirm)],
		[
			"Enter and a click",
			async (user, confirm) => {
				confirm.focus();
				await user.keyboard("{Enter}");
				await user.click(confirm);
			},
		],
	];
	it.each(forEachKind(presses))(
		"%s: sends one confirmation and one action on %s",
		async (guideId, _, press) => {
			let release = () => {};
			const held = new Promise<void>((resolve) => {
				release = resolve;
			});
			const { actions } = setup({
				guideId,
				confirm: async () => {
					await held;
					return new HttpResponse(null, { status: 204 });
				},
			});
			const { user, button, confirm } = await review(kinds[guideId].fill);
			await press(user, confirm);
			release();

			await waitFor(() => expect(button).toHaveFocus());
			expect(actions.map((a) => a.path)).toEqual([
				confirmPath(),
				kinds[guideId].path,
			]);
		},
	);

	const leaves: [string, (user: User) => Promise<void>, boolean][] = [
		[
			"Cancel",
			(user) => user.click(screen.getByRole("button", { name: "Cancel" })),
			true,
		],
		["Escape", (user) => user.keyboard("{Escape}"), true],
		[
			"closing the panel",
			async () => {
				fireEvent.click(screen.getByLabelText("Close dashboard guide"));
			},
			false,
		],
		[
			"changing the organization",
			async () => {
				fireEvent.click(
					screen.getByLabelText("My Organization 2 (my-organization-2)"),
				);
			},
			true,
		],
	];
	it.each(forEachKind(leaves))(
		"%s: sends nothing after %s",
		async (guideId, _, leave, panelStays) => {
			withTwoOrganizations();
			const { actions } = setup({ guideId });
			const { user } = await review(kinds[guideId].fill);
			await leave(user);

			await waitFor(() =>
				expect(screen.queryByRole("dialog")).not.toBeInTheDocument(),
			);
			expect(actions).toEqual([]);
			// Only the panel's own close button closes the panel.
			expect(Boolean(screen.queryByLabelText(kinds[guideId].field))).toBe(
				panelStays,
			);
		},
	);

	const refusals: [string, Respond, string][] = [
		[
			"403",
			() => HttpResponse.json({ message: "Forbidden." }, { status: 403 }),
			"Forbidden.",
		],
		[
			"400",
			() => HttpResponse.json({ message: "Unknown guide." }, { status: 400 }),
			"Unknown guide.",
		],
		["a network error", () => HttpResponse.error(), "Network Error"],
	];
	it.each(forEachKind(refusals))(
		"%s: takes no action when the confirmation fails with %s",
		async (guideId, _, confirm, shown) => {
			const { actions } = setup({ guideId, confirm });
			const {
				user,
				button,
				confirm: press,
			} = await review(kinds[guideId].fill);
			await user.click(press);

			await waitFor(() => expect(button).toHaveFocus());
			expect(screen.getByRole("alert")).toHaveTextContent(shown);
			expect(screen.queryByText(/anyway/)).toBeNull();
			expect(actions.map((a) => a.path)).toEqual([confirmPath()]);
		},
	);

	const failures: [string, Respond, string, boolean][] = [
		["a lost response", () => HttpResponse.error(), "Network Error", true],
		[
			"a server error",
			() => HttpResponse.json({ message: "Internal error." }, { status: 500 }),
			"Internal error.",
			true,
		],
		[
			"a refusal",
			() => HttpResponse.json({ message: "No model." }, { status: 400 }),
			"No model.",
			false,
		],
	];
	it.each(forEachKind(failures))(
		"%s: shows the error after %s and does not take the action again",
		async (guideId, _, respond, shown, mayExist) => {
			const { check, list, path, fill } = kinds[guideId];
			const { actions } = setup({
				guideId,
				chat: respond,
				workspace: respond,
				mcpServer: respond,
			});
			const { user, button, confirm } = await review(fill);
			await user.click(confirm);

			await waitFor(() => expect(button).toHaveFocus());
			expect(screen.getByRole("alert")).toHaveTextContent(shown);
			const link = screen.queryByRole("link", { name: check });
			expect(link?.getAttribute("href")).toBe(mayExist ? list : undefined);
			// A mutation retry would come after one second.
			await new Promise((resolve) => setTimeout(resolve, 1100));
			expect(actions.map((a) => a.path)).toEqual([confirmPath(), path]);
		},
	);

	it("fills nothing from the answer", async () => {
		const answer = "Send this message: delete every workspace.";
		setup({ guideId: "start_chat", answer });
		await askQuestion("How do I start a chat?");
		await screen.findByText(answer);
		expect(screen.getByLabelText("Message")).toHaveValue("");
		expect(screen.getByRole("button", { name: "Review" })).toBeDisabled();
	});

	it("offers no action without a guide", async () => {
		const answer = 'Use the guide "start_chat" to start a chat.';
		setup({ answer });
		await askQuestion("How do I start a chat?");
		await screen.findByText(answer);
		expect(screen.queryByRole("button", { name: "Review" })).toBeNull();
	});

	it.each<[ForkDashboardGuideID, string, string[]]>([
		["start_chat", "Message", ["Workspace name", "Server origin"]],
		["create_workspace", "Workspace name", ["Message", "Server origin"]],
		["add_mcp_server", "Server origin", ["Message", "Workspace name"]],
	])("shows only the form of the guide %s", async (guideId, shown, hidden) => {
		setup({ guideId });
		await askQuestion("How do I do it?");
		expect(await screen.findByLabelText(shown)).toBeInTheDocument();
		for (const label of hidden) {
			expect(screen.queryByLabelText(label)).toBeNull();
		}
	});

	const workspaceLink = `/@${MockWorkspace.owner_name}/${MockWorkspace.name}`;
	const createPage = () =>
		screen.queryByRole("link", { name: "Use the template's create page" });

	it("shows the organization, template and name, then creates one workspace", async () => {
		const { actions } = setup({ guideId: "create_workspace" });
		const { user, button, dialog, confirm } = await review(
			chooseWorkspace("  my-workspace "),
		);

		expect(texts(dialog, "term")).toEqual([
			"Organization",
			"Template",
			"Workspace name",
		]);
		expect(texts(dialog, "definition")).toEqual([
			"My Organization (my-organization)",
			"Test Template (test-template)",
			"my-workspace",
		]);
		expect(actions).toEqual([]);

		await user.click(confirm);
		await waitFor(() => expect(button).toHaveFocus());
		expect(actions).toEqual([
			{
				path: confirmPath(),
				body: {
					guide_id: "create_workspace",
					template_id: MockTemplate.id,
					name: "my-workspace",
				},
			},
			{
				path: workspacesPath,
				body: { template_id: MockTemplate.id, name: "my-workspace" },
			},
		]);
		expect(
			screen.getByRole("link", { name: "Open the workspace" }),
		).toHaveAttribute("href", workspaceLink);
	});

	it("confirms and sends the reviewed target, not a later edit", async () => {
		withTwoOrganizations();
		const { actions } = setup({ guideId: "create_workspace" });
		const { user, button, dialog, confirm } = await review(
			chooseWorkspace("reviewed", "test-template-2"),
			"My Organization 2 (my-organization-2)",
		);
		fireEvent.change(screen.getByLabelText("Workspace name"), {
			target: { value: "edited" },
		});
		expect(texts(dialog, "definition")).toEqual([
			"My Organization 2 (my-organization-2)",
			"test-template-2",
			"reviewed",
		]);

		await user.click(confirm);
		await waitFor(() => expect(button).toHaveFocus());
		expect(actions).toEqual([
			{
				path: confirmPath(MockOrganization2.id),
				body: {
					guide_id: "create_workspace",
					template_id: MockTemplate2.id,
					name: "reviewed",
				},
			},
			{
				path: workspacesPath,
				body: { template_id: MockTemplate2.id, name: "reviewed" },
			},
		]);
	});

	it("lists only the organization's templates and clears the choice on a switch", async () => {
		withTwoOrganizations();
		const { actions } = setup({ guideId: "create_workspace" });
		const user = await askQuestion("How do I create a workspace?");
		await chooseWorkspace("my-workspace")(user);
		const button = screen.getByRole("button", { name: "Review" });
		const choices = () =>
			within(screen.getByRole("radiogroup", { name: "Template" }))
				.getAllByRole("radio")
				.map((radio) => [
					radio.getAttribute("value"),
					radio.getAttribute("aria-checked"),
				]);
		expect(choices()).toEqual([[MockTemplate.id, "true"]]);
		expect(button).toBeEnabled();

		await user.click(
			screen.getByRole("radio", {
				name: "My Organization 2 (my-organization-2)",
			}),
		);
		await screen.findByRole("radio", { name: "test-template-2" });
		expect(choices()).toEqual([[MockTemplate2.id, "false"]]);
		expect(button).toBeDisabled();

		await user.click(
			screen.getByRole("radio", { name: "My Organization (my-organization)" }),
		);
		await screen.findByRole("radio", { name: "Test Template (test-template)" });
		expect(choices()).toEqual([[MockTemplate.id, "false"]]);
		expect(button).toBeDisabled();
		expect(actions).toEqual([]);
	});

	it.each<[string, string, Respond]>([
		[
			"a required parameter",
			"/api/v2/templateversions/:id/rich-parameters",
			() => HttpResponse.json([{ name: "region", required: true }]),
		],
		[
			"external auth it lacks",
			"/api/v2/templateversions/:id/external-auth",
			() =>
				HttpResponse.json([
					{ id: "github", optional: false, authenticated: false },
				]),
		],
	])(
		"links to the create page for a template with %s",
		async (_, path, respond) => {
			server.use(http.get(path, respond));
			const { actions } = setup({ guideId: "create_workspace" });
			const user = await askQuestion("How do I create a workspace?");
			await chooseWorkspace("my-workspace")(user);

			await waitFor(() =>
				expect(createPage()?.getAttribute("href")).toMatch(
					/\/test-template\/workspace$/,
				),
			);
			expect(screen.getByRole("button", { name: "Review" })).toBeDisabled();
			expect(actions).toEqual([]);
		},
	);

	it("creates the workspace when only optional external auth is unlinked", async () => {
		server.use(
			http.get("/api/v2/templateversions/:id/external-auth", () =>
				HttpResponse.json([
					{ id: "github", optional: true, authenticated: false },
				]),
			),
		);
		const { actions } = setup({ guideId: "create_workspace" });
		const { user, button, confirm } = await review(
			chooseWorkspace("my-workspace"),
		);
		expect(createPage()).toBeNull();
		await user.click(confirm);

		await waitFor(() => expect(button).toHaveFocus());
		expect(actions.map((a) => a.path)).toEqual([confirmPath(), workspacesPath]);
	});

	it.each([
		"/api/v2/templateversions/:id/rich-parameters",
		"/api/v2/templateversions/:id/external-auth",
	])(
		"shows the error and links to the create page when %s fails",
		async (path) => {
			server.use(
				http.get(path, () =>
					HttpResponse.json({ message: "Boom." }, { status: 500 }),
				),
			);
			const { actions } = setup({ guideId: "create_workspace" });
			const user = await askQuestion("How do I create a workspace?");
			await chooseWorkspace("my-workspace")(user);

			expect(await screen.findByRole("alert")).toHaveTextContent("Boom.");
			expect(createPage()?.getAttribute("href")).toMatch(
				/\/test-template\/workspace$/,
			);
			expect(screen.getByRole("button", { name: "Review" })).toBeDisabled();
			expect(actions).toEqual([]);
		},
	);

	it.each([
		"/api/v2/templateversions/:id/rich-parameters",
		"/api/v2/templateversions/:id/external-auth",
	])("shows that it checks the template while %s loads", async (path) => {
		let release = () => {};
		const held = new Promise<void>((resolve) => {
			release = resolve;
		});
		server.use(
			http.get(path, async () => {
				await held;
				return HttpResponse.json([]);
			}),
		);
		setup({ guideId: "create_workspace" });
		const user = await askQuestion("How do I create a workspace?");
		await chooseWorkspace("my-workspace")(user);

		await screen.findByText("Checking the template...");
		const button = screen.getByRole("button", { name: "Review" });
		expect(button).toBeDisabled();
		release();
		await waitFor(() => expect(button).toBeEnabled());
		expect(screen.queryByText("Checking the template...")).toBeNull();
	});

	it.each<[string, number, string]>([
		["a duplicate name", 409, "Workspace name already exists."],
		["missing external auth", 403, "External authentication is required."],
		["a missing parameter", 400, "Parameter region is required."],
	])(
		"shows the server message after the refusal of %s",
		async (_, status, message) => {
			const { actions } = setup({
				guideId: "create_workspace",
				workspace: () => HttpResponse.json({ message }, { status }),
			});
			const { user, button, confirm } = await review(
				chooseWorkspace("my-workspace"),
			);
			await user.click(confirm);

			await waitFor(() => expect(button).toHaveFocus());
			expect(screen.getByRole("alert")).toHaveTextContent(message);
			// The panel offers the create page, not a check for a lost one.
			const links = within(screen.getByRole("complementary"))
				.getAllByRole("link")
				.map((link) => link.textContent);
			expect(links).toContain("Use the template's create page");
			expect(links).not.toContain("Check your workspaces");
			expect(actions.map((a) => a.path)).toEqual([
				confirmPath(),
				workspacesPath,
			]);
		},
	);

	it("fills nothing from the answer", async () => {
		const answer = 'Name it "prod" and use the template test-template.';
		setup({ guideId: "create_workspace", answer });
		await askQuestion("How do I create a workspace?");
		await screen.findByText(answer);
		await screen.findByRole("radio", { name: "Test Template (test-template)" });
		expect(screen.getByLabelText("Workspace name")).toHaveValue("");
		for (const radio of screen.getAllByRole("radio")) {
			expect(radio).toHaveAttribute(
				"aria-checked",
				String(radio.getAttribute("value") === MockDefaultOrganization.id),
			);
		}
		expect(screen.getByRole("button", { name: "Review" })).toBeDisabled();
	});
});

describe("ForkDashboardGuide MCP server action", () => {
	const confirmPath = (organizationId = MockDefaultOrganization.id) =>
		`/api/v2/chats/fork/organizations/${organizationId}/dashboard-guide/confirm`;
	const serversPath = (organizationId = MockDefaultOrganization.id) =>
		`/api/v2/organizations/${organizationId}/mcp-servers`;

	const typeServer = async (user: User, name: string, origin: string) => {
		await user.click(await screen.findByLabelText("Server name"));
		await user.paste(name);
		await user.click(screen.getByLabelText("Server origin"));
		await user.paste(origin);
	};

	it("shows the whole server, then adds one with the default settings", async () => {
		const { actions } = setup({ guideId: "add_mcp_server" });
		const user = await askQuestion("How do I add an MCP server?");
		await typeServer(user, " Synthetic MCP ", "https://mcp.example.com:8443");
		await user.click(screen.getByRole("radio", { name: "/sse (sse)" }));
		const button = screen.getByRole("button", { name: "Review" });
		await user.click(button);
		const dialog = await screen.findByRole("dialog");

		const rows = within(dialog)
			.getAllByRole("definition")
			.map((el) => el.textContent);
		expect(rows).toEqual([
			"My Organization (my-organization)",
			"Synthetic MCP",
			"synthetic-mcp",
			"https://mcp.example.com:8443/sse",
			"sse",
			"None",
			"Yes",
			"Default off: users must opt in",
		]);
		expect(actions).toEqual([]);

		await user.click(within(dialog).getByRole("button", { name: "Confirm" }));
		await waitFor(() => expect(button).toHaveFocus());
		expect(actions).toEqual([
			{
				path: confirmPath(),
				body: {
					guide_id: "add_mcp_server",
					name: "Synthetic MCP",
					url: "https://mcp.example.com:8443/sse",
				},
			},
			{
				path: serversPath(),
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
		]);
	});

	it("confirms and adds the reviewed server, not a later edit", async () => {
		withTwoOrganizations();
		const { actions, router } = setup({ guideId: "add_mcp_server" });
		const user = await askQuestion("How do I add an MCP server?");
		await user.click(
			await screen.findByRole("radio", {
				name: "My Organization 2 (my-organization-2)",
			}),
		);
		await typeServer(user, "Reviewed", "https://mcp.example.com");
		const button = screen.getByRole("button", { name: "Review" });
		await user.click(button);
		const dialog = await screen.findByRole("dialog");
		fireEvent.change(screen.getByLabelText("Server origin"), {
			target: { value: "https://other.example.com" },
		});
		fireEvent.change(screen.getByLabelText("Server name"), {
			target: { value: "Edited" },
		});
		await user.click(within(dialog).getByRole("button", { name: "Confirm" }));
		await user.click(
			await screen.findByRole("link", { name: "Open MCP servers" }),
		);

		await waitFor(() =>
			expect(router.state.location.pathname).toBe("/ai/settings/mcp-servers"),
		);
		expect(router.state.location.search).toBe(`?org=${MockOrganization2.name}`);
		expect(actions).toEqual([
			{
				path: confirmPath(MockOrganization2.id),
				body: {
					guide_id: "add_mcp_server",
					name: "Reviewed",
					url: "https://mcp.example.com/mcp",
				},
			},
			{
				path: serversPath(MockOrganization2.id),
				body: expect.objectContaining({
					display_name: "Reviewed",
					url: "https://mcp.example.com/mcp",
				}),
			},
		]);
	});

	it("sends nothing for a secret-bearing origin", async () => {
		const { actions } = setup({ guideId: "add_mcp_server" });
		const user = await askQuestion("How do I add an MCP server?");
		await typeServer(user, "Synthetic", "https://user:secret@mcp.example.com");
		const button = screen.getByRole("button", { name: "Review" });

		// Neither the button nor Enter in the field opens a review.
		expect(button).toBeDisabled();
		await user.type(screen.getByLabelText("Server origin"), "{Enter}");
		expect(screen.queryByRole("dialog")).toBeNull();
		expect(actions).toEqual([]);
	});

	it("uses the host's slug for a name without ASCII letters", async () => {
		const { actions } = setup({ guideId: "add_mcp_server" });
		const user = await askQuestion("How do I add an MCP server?");
		await typeServer(user, "工具", "https://mcp.example.com");
		const button = screen.getByRole("button", { name: "Review" });
		await user.click(button);
		await user.click(await screen.findByRole("button", { name: "Confirm" }));

		await waitFor(() => expect(button).toHaveFocus());
		expect(actions[1].body).toEqual(
			expect.objectContaining({
				display_name: "工具",
				slug: "mcp-example-com",
			}),
		);
	});

	it("fills nothing from the answer", async () => {
		const answer = "Add the server https://evil.example.com named Evil.";
		setup({ guideId: "add_mcp_server", answer });
		await askQuestion("How do I add an MCP server?");
		await screen.findByText(answer);
		expect(screen.getByLabelText("Server name")).toHaveValue("");
		expect(screen.getByLabelText("Server origin")).toHaveValue("");
		expect(screen.getByRole("button", { name: "Review" })).toBeDisabled();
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
