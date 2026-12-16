// This file is fork code: tests for the fork-project-templates experiment's
// project templates dialog.

import { render, renderHook, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { type QueryClient, QueryClientProvider } from "react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { API } from "#/api/api";
import * as forkChatProjectTemplatesApi from "#/api/forkChatProjectTemplates";
import { getTemplatesQueryKey } from "#/api/queries/templates";
import type { ChatProject } from "#/api/typesGenerated";
import { ThemeOverride } from "#/contexts/ThemeProvider";
import {
	MockChatProject,
	MockChatProjectTemplate,
	MockChatProjectWithTemplates,
	MockTemplate,
} from "#/testHelpers/entities";
import { createTestQueryClient } from "#/testHelpers/renderHelpers";
import themes, { DEFAULT_THEME } from "#/theme";
import {
	ForkProjectTemplatesDialog,
	useForkProjectTemplates,
} from "./ForkProjectTemplatesDialog";

const dashboard = vi.hoisted((): { experiments: string[] } => ({
	experiments: [],
}));
vi.mock("#/modules/dashboard/useDashboard", () => ({
	useDashboard: () => ({ experiments: dashboard.experiments }),
}));

const noDefault = "00000000-0000-0000-0000-000000000000";

const renderDialog = (
	project: ChatProject,
	queryClient: QueryClient = createTestQueryClient(),
) => {
	render(
		<ThemeOverride theme={themes[DEFAULT_THEME]}>
			<QueryClientProvider client={queryClient}>
				<ForkProjectTemplatesDialog
					project={project}
					open
					onOpenChange={() => {}}
					onCloseAutoFocus={() => {}}
				/>
			</QueryClientProvider>
		</ThemeOverride>,
	);
	return userEvent.setup();
};

const chooseOption = async (
	user: ReturnType<typeof userEvent.setup>,
	combobox: string,
	option: string,
) => {
	await user.click(screen.getByRole("combobox", { name: combobox }));
	await user.click(await screen.findByRole("option", { name: option }));
};

describe("ForkProjectTemplatesDialog", () => {
	let updateProject: ReturnType<typeof vi.spyOn>;

	beforeEach(() => {
		vi.spyOn(API, "getTemplates").mockResolvedValue([MockTemplate]);
		updateProject = vi
			.spyOn(API.experimental, "updateChatProject")
			.mockResolvedValue(MockChatProjectWithTemplates);
	});

	afterEach(() => {
		vi.restoreAllMocks();
		dashboard.experiments = [];
	});

	it("attaches a chosen template and offers only attachable ones", async () => {
		// The ineligible templates share the eligible one's name, so the
		// option lookup below fails if any of them is offered.
		vi.mocked(API.getTemplates).mockResolvedValue([
			MockTemplate,
			{ ...MockTemplate, id: "deprecated", deprecated: true },
			{ ...MockTemplate, id: "no-agents", agents_allowed: false },
			{ ...MockTemplate, id: "other-org", organization_id: "other" },
			{ ...MockTemplate, id: MockChatProjectTemplate.id },
		]);
		const attach = vi
			.spyOn(forkChatProjectTemplatesApi, "attachChatProjectTemplate")
			.mockResolvedValue();
		const user = renderDialog(MockChatProjectWithTemplates);

		await user.click(
			await screen.findByRole("combobox", { name: "Attach a template" }),
		);
		await user.click(
			await screen.findByRole("option", { name: MockTemplate.display_name }),
		);
		await user.click(screen.getByRole("button", { name: "Attach" }));

		await waitFor(() =>
			expect(attach).toHaveBeenCalledWith(
				MockChatProject.organization_id,
				MockChatProject.id,
				MockTemplate.id,
			),
		);
		expect(updateProject).not.toHaveBeenCalled();
	});

	it("keeps the loaded templates attachable when a refetch fails", async () => {
		const attach = vi
			.spyOn(forkChatProjectTemplatesApi, "attachChatProjectTemplate")
			.mockResolvedValue();
		const queryClient = createTestQueryClient();
		const user = renderDialog(MockChatProjectWithTemplates, queryClient);
		await screen.findByRole("combobox", { name: "Attach a template" });

		vi.mocked(API.getTemplates).mockRejectedValue(new Error("offline"));
		await queryClient.refetchQueries({
			queryKey: getTemplatesQueryKey({ deprecated: false }),
		});
		await waitFor(() =>
			expect(
				queryClient.getQueryState(getTemplatesQueryKey({ deprecated: false }))
					?.status,
			).toBe("error"),
		);

		await chooseOption(user, "Attach a template", MockTemplate.display_name);
		await user.click(screen.getByRole("button", { name: "Attach" }));

		await waitFor(() =>
			expect(attach).toHaveBeenCalledWith(
				MockChatProject.organization_id,
				MockChatProject.id,
				MockTemplate.id,
			),
		);
	});

	it("detaches a template", async () => {
		const detach = vi
			.spyOn(forkChatProjectTemplatesApi, "detachChatProjectTemplate")
			.mockResolvedValue();
		const user = renderDialog(MockChatProjectWithTemplates);

		await user.click(screen.getByRole("button", { name: "Detach Docker" }));

		await waitFor(() =>
			expect(detach).toHaveBeenCalledWith(
				MockChatProject.organization_id,
				MockChatProject.id,
				MockChatProjectTemplate.id,
			),
		);
	});

	it("sends only limit_templates when the switch changes", async () => {
		const user = renderDialog(MockChatProjectWithTemplates);

		await user.click(
			screen.getByRole("switch", { name: "Limit chats to these templates" }),
		);

		await waitFor(() =>
			expect(updateProject).toHaveBeenCalledWith(
				MockChatProject.organization_id,
				MockChatProject.id,
				{ limit_templates: false },
			),
		);
	});

	it("sends only the template ID when the default changes", async () => {
		const user = renderDialog(MockChatProjectWithTemplates);

		await chooseOption(user, "Default template", "None");

		await waitFor(() =>
			expect(updateProject).toHaveBeenCalledWith(
				MockChatProject.organization_id,
				MockChatProject.id,
				{ default_template: { template_id: noDefault } },
			),
		);
	});

	it("clears a default the editor cannot see", async () => {
		const user = renderDialog({
			...MockChatProjectWithTemplates,
			default_template: undefined,
		});

		await user.click(screen.getByRole("button", { name: "Clear default" }));

		await waitFor(() =>
			expect(updateProject).toHaveBeenCalledWith(
				MockChatProject.organization_id,
				MockChatProject.id,
				{ default_template: { template_id: noDefault } },
			),
		);
	});

	it("does not load templates without update permission", () => {
		const getTemplates = vi.mocked(API.getTemplates);
		renderDialog({
			...MockChatProjectWithTemplates,
			permissions: { ...MockChatProject.permissions, update: false },
		});

		expect(getTemplates).not.toHaveBeenCalled();
	});
});

describe("useForkProjectTemplates", () => {
	afterEach(() => {
		dashboard.experiments = [];
	});

	it("hides the templates row without the experiment", () => {
		const { result } = renderHook(() =>
			useForkProjectTemplates(MockChatProjectWithTemplates),
		);
		expect(result.current.row).toBeUndefined();
	});

	it("counts visible and hidden templates with the experiment", () => {
		dashboard.experiments = ["fork-project-templates"];
		const { result } = renderHook(() =>
			useForkProjectTemplates(MockChatProjectWithTemplates),
		);
		expect(result.current.row?.count).toBe(3);
	});
});
