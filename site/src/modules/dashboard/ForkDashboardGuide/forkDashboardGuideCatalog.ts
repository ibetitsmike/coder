import { matchPath } from "react-router";
import type { ForkDashboardGuideID } from "#/api/typesGenerated";
import type { Permissions } from "#/modules/permissions";

/** The attribute that marks a control the guide may highlight. */
const forkDashboardGuideTargetAttribute = "data-fork-dashboard-guide";

type ForkDashboardGuideStep = {
	/** Route patterns of the page that holds the control. */
	routes: string[];
	/** Where "Show me" opens this step. A step without one is reached from the step before it. */
	href?: string;
	/** The value of the target attribute on the control. */
	target: string;
	/** Names the control in status messages. */
	label: string;
	instruction: string;
	/** Explains why the control is not on the page. */
	missingReason: string;
};

type ForkDashboardGuideEntry = {
	title: string;
	explanation: string;
	steps: [ForkDashboardGuideStep, ...ForkDashboardGuideStep[]];
	/** Checked before navigation, so a denied guide explains instead of moving. */
	denial?: { isAllowed: (permissions: Permissions) => boolean; reason: string };
};

// The server only returns these IDs, and each step names one marked
// control, so the guide can reach no other control.
export const forkDashboardGuides: Record<
	ForkDashboardGuideID,
	ForkDashboardGuideEntry
> = {
	create_workspace: {
		title: "Create a workspace",
		explanation:
			'Select "New workspace", pick a template, fill in its parameters and select "Create workspace".',
		steps: [
			{
				routes: ["/workspaces"],
				href: "/workspaces",
				target: "new-workspace",
				label: 'The "New workspace" button',
				instruction: 'Select "New workspace" and pick a template.',
				missingReason: "Reload the page and try again.",
			},
			{
				routes: [
					"/templates/:organization/:template/workspace",
					"/templates/:template/workspace",
				],
				target: "workspace-name",
				label: 'The "Workspace name" field',
				instruction:
					'Name the workspace, fill in its parameters and select "Create workspace".',
				missingReason:
					"The template may not be ready. Check the page for errors.",
			},
		],
		denial: {
			isAllowed: (permissions) => permissions.createWorkspace,
			reason:
				"You cannot create workspaces. Ask an administrator for access to a template.",
		},
	},
	start_chat: {
		title: "Start a chat",
		explanation:
			"Type your request in the chat box, pick a model and press Enter to send it.",
		steps: [
			{
				routes: ["/agents"],
				href: "/agents",
				target: "chat-message",
				label: "The chat box",
				instruction: "Type your request and press Enter to send it.",
				missingReason:
					"You may lack Coder Agents access, or no chat model is configured.",
			},
		],
	},
	add_mcp_server: {
		title: "Add an MCP server",
		explanation:
			'Select "Add server", enter the server URL and its authentication, then save the server.',
		steps: [
			{
				routes: ["/ai/settings/mcp-servers"],
				href: "/ai/settings/mcp-servers",
				target: "add-mcp-server",
				label: 'The "Add server" button',
				instruction: 'Select "Add server".',
				missingReason:
					"You need permission to create MCP servers in an organization.",
			},
			{
				routes: ["/ai/settings/mcp-servers/add"],
				target: "mcp-server-display-name",
				label: 'The "Display name" field',
				instruction:
					"Name the server, enter its URL and authentication, then save it.",
				missingReason:
					"You need permission to create MCP servers in this organization.",
			},
		],
	},
};

/** Returns the index of the step whose page is open, or -1. */
export const forkDashboardGuideStepAt = (
	id: ForkDashboardGuideID,
	pathname: string,
): number =>
	forkDashboardGuides[id].steps.findIndex((step) =>
		step.routes.some((route) => matchPath(route, pathname)),
	);

const isHidden = (element: HTMLElement): boolean => {
	if (element.closest("[hidden], [aria-hidden='true'], [inert]")) {
		return true;
	}
	for (
		let node: HTMLElement | null = element;
		node;
		node = node.parentElement
	) {
		const style = getComputedStyle(node);
		if (style.display === "none" || style.visibility === "hidden") {
			return true;
		}
	}
	return false;
};

/** Returns why the guide must not focus the control, or undefined. */
const controlProblem = (control: HTMLElement): string | undefined => {
	if (
		control.matches(":disabled, [aria-disabled='true']") ||
		control.getAttribute("contenteditable") === "false"
	) {
		return "disabled";
	}
	if (
		((control instanceof HTMLInputElement ||
			control instanceof HTMLTextAreaElement) &&
			control.readOnly) ||
		control.getAttribute("aria-readonly") === "true"
	) {
		return "read-only";
	}
	if (isHidden(control)) {
		return "hidden";
	}
	return undefined;
};

type ControlLookup = { control: HTMLElement | null; problem?: string };

/** Finds the first usable control marked with the target, or why the marked controls are not usable. */
export const findForkDashboardGuideControl = (
	target: string,
): ControlLookup => {
	let problem: string | undefined;
	for (const control of document.querySelectorAll<HTMLElement>(
		`[${forkDashboardGuideTargetAttribute}="${target}"]`,
	)) {
		const controlIssue = controlProblem(control);
		if (!controlIssue) {
			return { control };
		}
		problem ??= controlIssue;
	}
	return { control: null, problem };
};
