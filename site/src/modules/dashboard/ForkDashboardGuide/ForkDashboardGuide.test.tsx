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
import { MockChat } from "#/testHelpers/chatEntities";
import {
	MockDefaultOrganization,
	MockOrganization2,
	MockPermissions,
	MockUserOwner,
} from "#/testHelpers/entities";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import { ForkDashboardGuideMenuItem } from "./ForkDashboardGuide";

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

const setup = ({
	guideId,
	answer = "Synthetic answer.",
	experiments = ["fork-dashboard-guide"],
	home = <h1>Home</h1>,
	workspaces = workspacesPage,
	confirm = () => new HttpResponse(null, { status: 204 }),
	chat = () => HttpResponse.json(MockChat),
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
	pending?: Promise<void>;
	route?: string;
} = {}) => {
	const requests: { organizationId: unknown; body: unknown }[] = [];
	// The confirmations and chat requests the guide sent, in order.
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

describe("ForkDashboardGuide start chat action", () => {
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
	const ChatList: React.FC = () => {
		useInfiniteQuery(infiniteChats());
		return <h1>Home</h1>;
	};

	/** Asks for start_chat, writes the message, and opens the review. */
	const review = async (message: string, organization?: string) => {
		const user = await askQuestion("How do I start a chat?");
		const field = await screen.findByLabelText("Message");
		if (organization) {
			await user.click(screen.getByRole("radio", { name: organization }));
		}
		await user.click(field);
		await user.paste(message);
		const button = screen.getByRole("button", { name: "Review" });
		await user.click(button);
		const dialog = await screen.findByRole("dialog");
		const confirm = within(dialog).getByRole("button", { name: "Confirm" });
		return { user, button, dialog, confirm };
	};

	it("shows the organization and the whole message, then starts one chat", async () => {
		const { actions } = setup({ guideId: "start_chat" });
		const message = `Line one\n  indented line ${"x".repeat(2000)}`;
		const { user, button, dialog, confirm } = await review(`  ${message}\n`);

		// The review must show the exact target the user confirms.
		const texts = (role: "term" | "definition") =>
			within(dialog)
				.getAllByRole(role)
				.map((el) => el.textContent);
		expect(texts("term")).toEqual(["Organization", "Message"]);
		expect(texts("definition")).toEqual([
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
			"Reviewed",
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
		const { user, confirm } = await review("Synthetic");
		expect(listed).toBe(1);
		await user.click(confirm);
		await waitFor(() => expect(listed).toBe(2));
	});

	it.each<
		[
			string,
			(
				user: ReturnType<typeof userEvent.setup>,
				confirm: HTMLElement,
			) => Promise<void>,
		]
	>([
		["a double click", (user, confirm) => user.dblClick(confirm)],
		[
			"Enter and a click",
			async (user, confirm) => {
				confirm.focus();
				await user.keyboard("{Enter}");
				await user.click(confirm);
			},
		],
	])("sends one confirmation and one chat on %s", async (_, press) => {
		let release = () => {};
		const held = new Promise<void>((resolve) => {
			release = resolve;
		});
		const { actions } = setup({
			guideId: "start_chat",
			confirm: async () => {
				await held;
				return new HttpResponse(null, { status: 204 });
			},
		});
		const { user, button, confirm } = await review("Once");
		await press(user, confirm);
		release();

		await waitFor(() => expect(button).toHaveFocus());
		expect(actions.map((a) => a.path)).toEqual([
			confirmPath(),
			"/api/v2/chats",
		]);
	});

	it.each<
		[
			string,
			(user: ReturnType<typeof userEvent.setup>) => Promise<void>,
			boolean,
		]
	>([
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
	])("sends nothing after %s", async (_, leave, panelStays) => {
		withTwoOrganizations();
		const { actions } = setup({ guideId: "start_chat" });
		const { user } = await review("Never sent");
		await leave(user);

		await waitFor(() =>
			expect(screen.queryByRole("dialog")).not.toBeInTheDocument(),
		);
		expect(actions).toEqual([]);
		// Only the panel's own close button closes the panel.
		expect(Boolean(screen.queryByLabelText("Message"))).toBe(panelStays);
	});

	it.each<[string, Respond, string]>([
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
	])(
		"starts no chat when the confirmation fails with %s",
		async (_, confirm, shown) => {
			const { actions } = setup({ guideId: "start_chat", confirm });
			const { user, button, confirm: press } = await review("Refused");
			await user.click(press);

			await waitFor(() => expect(button).toHaveFocus());
			expect(screen.getByRole("alert")).toHaveTextContent(shown);
			expect(screen.queryByText(/may have started/)).not.toBeInTheDocument();
			expect(actions.map((a) => a.path)).toEqual([confirmPath()]);
		},
	);

	it.each<[string, Respond, boolean]>([
		["a lost response", () => HttpResponse.error(), true],
		[
			"a server error",
			() => HttpResponse.json({ message: "Internal error." }, { status: 500 }),
			true,
		],
		[
			"a refusal",
			() => HttpResponse.json({ message: "No model." }, { status: 400 }),
			false,
		],
	])(
		"shows the error after %s and does not start the chat again",
		async (_, chat, mayExist) => {
			const { actions } = setup({ guideId: "start_chat", chat });
			const { user, button, confirm } = await review("Failed");
			await user.click(confirm);

			await waitFor(() => expect(button).toHaveFocus());
			expect(screen.getByRole("alert")).toBeInTheDocument();
			const check = screen.queryByRole("link", { name: "Check your chats" });
			expect(check?.getAttribute("href")).toBe(
				mayExist ? "/agents" : undefined,
			);
			// A mutation retry would come after one second.
			await new Promise((resolve) => setTimeout(resolve, 1100));
			expect(actions.map((a) => a.path)).toEqual([
				confirmPath(),
				"/api/v2/chats",
			]);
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

	it.each<[ForkDashboardGuideID | undefined]>([
		["create_workspace"],
		["add_mcp_server"],
		[undefined],
	])("offers no action for the guide %s", async (guideId) => {
		const answer = 'Use the guide "start_chat" to start a chat.';
		setup({ guideId, answer });
		await askQuestion("How do I start a chat?");
		await screen.findByText(answer);
		expect(screen.queryByLabelText("Message")).not.toBeInTheDocument();
	});
});
