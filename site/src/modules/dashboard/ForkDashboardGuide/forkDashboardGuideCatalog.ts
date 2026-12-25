import type { ForkDashboardGuideID } from "#/api/typesGenerated";
import type { Permissions } from "#/modules/permissions";

type ForkDashboardGuideEntry = {
	title: string;
	route: string;
	explanation: string;
	findControl: () => HTMLElement | null;
	/** Explains why the control is not on the page after navigation. */
	missingReason: string;
	/** Checked before navigation, so a denied guide explains instead of moving. */
	denial?: { isAllowed: (permissions: Permissions) => boolean; reason: string };
};

const findControlByText = (label: string): HTMLElement | null => {
	for (const control of document.querySelectorAll<HTMLElement>(
		"button, a, [role='button']",
	)) {
		if (control.textContent?.trim() === label) {
			return control;
		}
	}
	return null;
};

// The server only returns these IDs, so the guide can reach no other control.
export const forkDashboardGuides: Record<
	ForkDashboardGuideID,
	ForkDashboardGuideEntry
> = {
	create_workspace: {
		title: "Create a workspace",
		route: "/workspaces",
		explanation:
			'Select "New workspace", pick a template, fill in its parameters and select "Create workspace".',
		findControl: () => findControlByText("New workspace"),
		missingReason:
			'The "New workspace" button is not on this page. Reload the page and try again.',
		denial: {
			isAllowed: (permissions) => permissions.createWorkspace,
			reason:
				"You cannot create workspaces. Ask an administrator for access to a template.",
		},
	},
	start_chat: {
		title: "Start a chat",
		route: "/agents",
		explanation:
			"Type your request in the chat box, pick a model and press Enter to send it.",
		findControl: () =>
			document.querySelector<HTMLElement>("[aria-label='Chat message']"),
		missingReason:
			"The chat box is not on this page. You may lack Coder Agents access, or no chat model is configured.",
	},
	add_mcp_server: {
		title: "Add an MCP server",
		route: "/ai/settings/mcp-servers",
		explanation:
			'Select "Add server", enter the server URL and its authentication, then save the server.',
		findControl: () => findControlByText("Add server"),
		missingReason:
			'The "Add server" button is not on this page. You need permission to create MCP servers in an organization.',
	},
};
