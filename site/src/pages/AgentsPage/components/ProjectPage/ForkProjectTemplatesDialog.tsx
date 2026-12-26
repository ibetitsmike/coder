// This file is fork code: the fork-project-templates experiment's project
// templates dialog and the hook that adds it to the project details panel.

import { useId, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import { getErrorDetail, getErrorMessage } from "#/api/errors";
import { updateChatProject } from "#/api/queries/chatProjects";
import { setChatProjectTemplate } from "#/api/queries/forkChatProjectTemplates";
import { templates } from "#/api/queries/templates";
import type { ChatProject, ChatProjectTemplate } from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { Avatar } from "#/components/Avatar/Avatar";
import { Button } from "#/components/Button/Button";
import {
	Dialog,
	DialogContent,
	DialogDescription,
	DialogFooter,
	DialogHeader,
	DialogTitle,
} from "#/components/Dialog/Dialog";
import { Label } from "#/components/Label/Label";
import { Loader } from "#/components/Loader/Loader";
import { RetryButton } from "#/components/RetryButton/RetryButton";
import {
	Select,
	SelectContent,
	SelectItem,
	SelectTrigger,
	SelectValue,
} from "#/components/Select/Select";
import { Switch } from "#/components/Switch/Switch";
import { toast } from "#/components/Toaster/toast";
import { useDashboard } from "#/modules/dashboard/useDashboard";
import { NIL_UUID } from "../../utils/modelOptions";
import { useDialogFocusReturn } from "../useDialogFocusReturn";

const templateLabel = (
	template: Pick<ChatProjectTemplate, "name" | "display_name">,
) => template.display_name || template.name;

const toastError = (error: unknown) =>
	toast.error(getErrorMessage(error, "Failed to change the templates."), {
		description: getErrorDetail(error),
	});

type ForkProjectTemplatesDialogProps = {
	readonly project: ChatProject;
	readonly open: boolean;
	readonly onOpenChange: (open: boolean) => void;
	readonly onCloseAutoFocus: (event: Event) => void;
};

/**
 * Edits a project's templates, limit and default template. Every control
 * saves on its own and sends only the setting it changes.
 */
export const ForkProjectTemplatesDialog: React.FC<
	ForkProjectTemplatesDialogProps
> = ({ project, open, onOpenChange, onCloseAutoFocus }) => {
	const queryClient = useQueryClient();
	const canEdit = project.permissions.update;
	const limitId = useId();
	const defaultId = useId();
	const templatesQuery = useQuery({
		...templates({ deprecated: false }),
		enabled: open && canEdit,
	});
	// The error toasts are mutation-level callbacks, so they still show
	// when the dialog closes while a request is in flight.
	const templateMutation = useMutation({
		...setChatProjectTemplate(queryClient),
		onError: toastError,
	});
	const updateMutation = useMutation({
		...updateChatProject(queryClient),
		onError: toastError,
	});
	const isPending = templateMutation.isPending || updateMutation.isPending;
	// The request replaces the default as a whole, so the old preset and
	// parameters go too. The zero ID clears it, even if the editor cannot see it.
	const setDefault = (templateId: string) =>
		updateMutation.mutate(
			{ project, request: { default_template: { template_id: templateId } } },
			// The dialog looks the same after it clears a hidden default.
			{ onSuccess: () => toast.success("Default template saved.") },
		);

	const attachedIds = project.templates.map((template) => template.id);
	const attachable = (templatesQuery.data ?? []).filter(
		(template) =>
			canEdit &&
			template.organization_id === project.organization_id &&
			template.agents_allowed &&
			!template.deprecated &&
			!attachedIds.includes(template.id),
	);
	const rows = [...project.templates, ...attachable].sort((a, b) =>
		templateLabel(a).localeCompare(templateLabel(b)),
	);
	const hiddenCount = project.hidden_template_count;

	return (
		<Dialog open={open} onOpenChange={onOpenChange}>
			<DialogContent onCloseAutoFocus={onCloseAutoFocus}>
				<DialogHeader>
					<DialogTitle>Project templates</DialogTitle>
					<DialogDescription>
						{canEdit
							? "Turn a template on to attach it to this project. This does not give anyone access to it."
							: "You need edit access to this project to change its templates."}
					</DialogDescription>
				</DialogHeader>
				<div className="flex flex-col gap-5 text-sm">
					{templatesQuery.error && (
						<ErrorAlert
							error={templatesQuery.error}
							actions={
								<RetryButton
									isRetrying={templatesQuery.isFetching}
									onRetry={() => void templatesQuery.refetch()}
								/>
							}
						/>
					)}
					{rows.length > 0 && (
						<ul className="-m-1 flex max-h-72 list-none flex-col gap-3 overflow-y-auto p-1">
							{rows.map((template) => (
								<li key={template.id} className="flex items-center gap-3">
									<Avatar
										size="sm"
										variant="icon"
										src={template.icon}
										fallback={templateLabel(template)}
									/>
									<span
										className="min-w-0 flex-1 truncate"
										title={templateLabel(template)}
									>
										{templateLabel(template)}
									</span>
									<Switch
										aria-label={templateLabel(template)}
										checked={attachedIds.includes(template.id)}
										disabled={!canEdit || isPending}
										onCheckedChange={(attached) =>
											templateMutation.mutate({
												project,
												templateId: template.id,
												attached,
											})
										}
									/>
								</li>
							))}
						</ul>
					)}
					{templatesQuery.isLoading && <Loader />}
					{attachedIds.length === 0 && hiddenCount === 0 && (
						<p className="m-0 text-content-secondary">
							No templates are attached to this project.
						</p>
					)}
					{hiddenCount > 0 && (
						<p className="m-0 text-content-secondary">
							You cannot access {hiddenCount} of the attached templates.
						</p>
					)}
					<div className="flex items-start justify-between gap-4">
						<div className="flex flex-col gap-1">
							<Label htmlFor={limitId}>Limit chats to these templates</Label>
							<p className="m-0 text-xs text-content-secondary">
								When on, agents can create workspaces only from the attached
								templates, and from none when nothing is attached.
							</p>
						</div>
						<Switch
							id={limitId}
							checked={project.limit_templates}
							disabled={!canEdit || isPending}
							onCheckedChange={(checked) =>
								updateMutation.mutate({
									project,
									request: { limit_templates: checked },
								})
							}
						/>
					</div>
					<div className="flex flex-col gap-2">
						<Label htmlFor={defaultId}>Default template</Label>
						<Select
							value={project.default_template?.template_id ?? NIL_UUID}
							disabled={!canEdit || isPending}
							onValueChange={setDefault}
						>
							<SelectTrigger id={defaultId}>
								<SelectValue />
							</SelectTrigger>
							<SelectContent>
								<SelectItem value={NIL_UUID}>None</SelectItem>
								{project.templates.map((template) => (
									<SelectItem key={template.id} value={template.id}>
										{templateLabel(template)}
									</SelectItem>
								))}
							</SelectContent>
						</Select>
						<p className="m-0 text-xs text-content-secondary">
							Agents use the default template unless they give a reason for
							another one.
							{canEdit &&
								" Changing the default or turning its template off clears its preset and parameters."}
						</p>
						{!project.default_template && (
							<div className="flex items-center justify-between gap-4">
								<p className="m-0 text-xs text-content-secondary">
									The default can also be a template that is not listed here,
									such as one you cannot access.
								</p>
								{canEdit && (
									<Button
										size="sm"
										variant="outline"
										disabled={isPending}
										onClick={() => setDefault(NIL_UUID)}
									>
										Clear default
									</Button>
								)}
							</div>
						)}
					</div>
				</div>
				<DialogFooter>
					<Button variant="outline" onClick={() => onOpenChange(false)}>
						Close
					</Button>
				</DialogFooter>
			</DialogContent>
		</Dialog>
	);
};

/** The details panel's templates row and dialog, if the experiment is on. */
export const useForkProjectTemplates = (project: ChatProject) => {
	const { experiments } = useDashboard();
	const [open, setOpen] = useState(false);
	const focusReturn = useDialogFocusReturn();
	if (!experiments.includes("fork-project-templates")) {
		return { row: undefined, dialog: null };
	}
	return {
		row: {
			count: project.templates.length + project.hidden_template_count,
			error: undefined,
			onOpen: (event: React.MouseEvent<HTMLButtonElement>) => {
				focusReturn.rememberTrigger(event);
				setOpen(true);
			},
		},
		dialog: (
			<ForkProjectTemplatesDialog
				project={project}
				open={open}
				onOpenChange={setOpen}
				onCloseAutoFocus={focusReturn.restoreFocus}
			/>
		),
	};
};
