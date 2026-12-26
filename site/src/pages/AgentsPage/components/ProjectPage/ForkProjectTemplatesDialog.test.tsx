// This file is fork code: tests for the fork-project-templates experiment's
// project templates dialog, opened from the project details panel.

import { renderHook, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClientProvider } from "react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { API } from "#/api/api";
import { chatProjectsKey } from "#/api/queries/chatProjects";
import { getTemplatesQueryKey } from "#/api/queries/templates";
import { toast } from "#/components/Toaster/toast";
import { MockChatProject, MockTemplate } from "#/testHelpers/entities";
import { MockChatProjectWithTemplates } from "#/testHelpers/forkChatProjectTemplates";
import {
	createTestQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import { useForkProjectTemplates } from "./ForkProjectTemplatesDialog";
import { ProjectDetailsPanel } from "./ProjectDetailsPanel";

vi.mock("#/hooks/useAuthenticated", () => ({
	useAuthenticated: () => ({ user: { id: "viewer" } }),
}));
const dashboard = vi.hoisted(() => ({ experiments: [""], organizations: [] }));
vi.mock("#/modules/dashboard/useDashboard", () => ({
	useDashboard: () => dashboard,
}));

const axios = API.getAxiosInstance();
const projectUrl = `/api/experimental/organizations/${MockChatProject.organization_id}/chats/projects/${MockChatProject.id}`;
const noDefault = "00000000-0000-0000-0000-000000000000";
const templatesKey = getTemplatesQueryKey({ deprecated: false });

const openDialog = async (project = MockChatProjectWithTemplates) => {
	const queryClient = createTestQueryClient();
	renderComponent(
		<QueryClientProvider client={queryClient}>
			<ProjectDetailsPanel project={project} />
		</QueryClientProvider>,
	);
	const user = userEvent.setup();
	await user.click(
		screen.getByRole("button", { name: "Templates: 3 templates" }),
	);
	return { user, queryClient };
};

const attachTestTemplate = async (user: ReturnType<typeof userEvent.setup>) => {
	await user.click(
		await screen.findByRole("switch", { name: MockTemplate.display_name }),
	);
	await waitFor(() =>
		expect(axios.request).toHaveBeenCalledExactlyOnceWith({
			method: "PUT",
			url: `${projectUrl}/templates/${MockTemplate.id}`,
		}),
	);
};

describe("ForkProjectTemplatesDialog", () => {
	beforeEach(() => {
		dashboard.experiments = ["fork-project-templates"];
		// The panel's other queries are not under test.
		vi.spyOn(axios, "get").mockRejectedValue(new Error("not mocked"));
		vi.spyOn(axios, "request").mockResolvedValue({});
		vi.spyOn(axios, "patch").mockResolvedValue({});
		vi.spyOn(API, "getTemplates").mockResolvedValue([MockTemplate]);
	});

	afterEach(() => {
		vi.restoreAllMocks();
	});

	it("attaches a chosen template and offers only attachable ones", async () => {
		// The ineligible templates share the eligible one's name, so the
		// switch lookup fails if any of them is offered.
		vi.mocked(API.getTemplates).mockResolvedValue([
			MockTemplate,
			{ ...MockTemplate, id: "deprecated", deprecated: true },
			{ ...MockTemplate, id: "no-agents", agents_allowed: false },
			{ ...MockTemplate, id: "other-org", organization_id: "other" },
			{ ...MockTemplate, id: MockChatProjectWithTemplates.templates[0].id },
		]);
		const { user } = await openDialog();

		await attachTestTemplate(user);
	});

	it("keeps the loaded templates attachable when a refetch fails", async () => {
		const { user, queryClient } = await openDialog();
		await screen.findByRole("switch", { name: MockTemplate.display_name });

		vi.mocked(API.getTemplates).mockRejectedValue(new Error("offline"));
		await queryClient.refetchQueries({ queryKey: templatesKey });
		await waitFor(() =>
			expect(queryClient.getQueryState(templatesKey)?.status).toBe("error"),
		);

		await attachTestTemplate(user);
	});

	it("detaches a template and refreshes the projects", async () => {
		const { user, queryClient } = await openDialog();
		const invalidate = vi.spyOn(queryClient, "invalidateQueries");

		await user.click(screen.getByRole("switch", { name: "Docker" }));

		await waitFor(() =>
			expect(axios.request).toHaveBeenCalledExactlyOnceWith({
				method: "DELETE",
				url: `${projectUrl}/templates/docker-template`,
			}),
		);
		await waitFor(() =>
			expect(invalidate).toHaveBeenCalledExactlyOnceWith({
				queryKey: chatProjectsKey,
				exact: true,
			}),
		);
	});

	it("sends only limit_templates, which keeps the default", async () => {
		const { user } = await openDialog();

		await user.click(
			screen.getByRole("switch", { name: "Limit chats to these templates" }),
		);

		await waitFor(() =>
			expect(axios.patch).toHaveBeenCalledExactlyOnceWith(projectUrl, {
				limit_templates: false,
			}),
		);
	});

	it.each([
		["another template", "Go", "go-template"],
		["None", "None", noDefault],
	])(
		"sends only the template ID to change the default to %s",
		async (_, name, template_id) => {
			const { user } = await openDialog({
				...MockChatProjectWithTemplates,
				templates: [
					...MockChatProjectWithTemplates.templates,
					{ id: "go-template", name: "go", display_name: "Go", icon: "" },
				],
				hidden_template_count: 1,
				default_template: {
					template_id: "docker-template",
					parameters: { region: "eu" },
				},
			});

			await user.click(
				screen.getByRole("combobox", { name: "Default template" }),
			);
			await user.click(await screen.findByRole("option", { name }));

			await waitFor(() =>
				expect(axios.patch).toHaveBeenCalledExactlyOnceWith(projectUrl, {
					default_template: { template_id },
				}),
			);
			expect(axios.request).not.toHaveBeenCalled();
		},
	);

	it("clears a default that the editor cannot see and confirms it", async () => {
		const success = vi.spyOn(toast, "success");
		const { user } = await openDialog({
			...MockChatProjectWithTemplates,
			default_template: undefined,
		});

		await user.click(screen.getByRole("button", { name: "Clear default" }));

		await waitFor(() =>
			expect(axios.patch).toHaveBeenCalledExactlyOnceWith(projectUrl, {
				default_template: { template_id: noDefault },
			}),
		);
		await waitFor(() =>
			expect(success).toHaveBeenCalledExactlyOnceWith(
				"Default template saved.",
			),
		);
	});

	it("does not load templates without update permission", async () => {
		await openDialog({
			...MockChatProjectWithTemplates,
			permissions: { ...MockChatProject.permissions, update: false },
		});

		expect(API.getTemplates).not.toHaveBeenCalled();
	});

	it("has no templates row without the experiment", () => {
		dashboard.experiments = [];
		const { result } = renderHook(() =>
			useForkProjectTemplates(MockChatProjectWithTemplates),
		);

		expect(result.current).toEqual({ row: undefined, dialog: null });
	});
});
