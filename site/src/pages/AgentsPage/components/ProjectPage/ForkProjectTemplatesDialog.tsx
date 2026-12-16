// This file is fork code: the fork-project-templates experiment's project
// templates dialog and the hook that adds it to the project details panel.

import { useId, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import { getErrorDetail, getErrorMessage } from "#/api/errors";
import { updateChatProject } from "#/api/queries/chatProjects";
import {
	attachChatProjectTemplateMutation,
	detachChatProjectTemplateMutation,
} from "#/api/queries/forkChatProjectTemplates";
import { templates } from "#/api/queries/templates";
import type {
	ChatProject,
	ChatProjectTemplate,
	UpdateChatProjectRequest,
} from "#/api/typesGenerated";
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
import { useDialogFocusReturn } from "../useDialogFocusReturn";

/** The zero template ID, which clears a project's default template. */
const noDefaultTemplateId = "00000000-0000-0000-0000-000000000000";

const templateLabel = (
	template: Pick<ChatProjectTemplate, "name" | "display_name">,
) => template.display_name || template.name;

const errorToast = (message: string) => (error: unknown) =>
	toast.error(getErrorMessage(error, message), {
		description: getErrorDetail(error),
	});

type ForkProjectTemplatesDialogProps = {
	readonly project: ChatProject;
	readonly open: boolean;
	readonly onOpenChange: (open: boolean) => void;
	readonly onCloseAutoFocus: (event: Event) => void;
};

/**
 * Dialog that attaches and detaches a project's templates, limits the
 * project's chats to them, and picks the project's default template. Every
 * control saves on its own, so a change sends only the field it edits.
 */
export const ForkProjectTemplatesDialog: React.FC<
	ForkProjectTemplatesDialogProps
> = ({ project, open, onOpenChange, onCloseAutoFocus }) => {
	const queryClient = useQueryClient();
	const canEdit = project.permissions.update;
	const limitId = useId();
	const defaultId = useId();
	const attachId = useId();
	const [selectedTemplateId, setSelectedTemplateId] = useState("");
	const templatesQuery = useQuery({
		...templates({ deprecated: false }),
		enabled: open && canEdit,
	});
	// The error toasts are mutation-level callbacks, so they still show
	// when the dialog closes while a request is in flight.
	const attachMutation = useMutation({
		...attachChatProjectTemplateMutation(queryClient),
		onError: errorToast("Failed to attach the template."),
	});
	const detachMutation = useMutation({
		...detachChatProjectTemplateMutation(queryClient),
		onError: errorToast("Failed to detach the template."),
	});
	const updateMutation = useMutation({
		...updateChatProject(queryClient),
		onError: errorToast("Failed to update the project."),
	});
	const isPending =
		attachMutation.isPending ||
		detachMutation.isPending ||
		updateMutation.isPending;
	const update = (request: UpdateChatProjectRequest) =>
		updateMutation.mutate({ project, request });

	const attached = project.templates;
	const attachable = templatesQuery.data?.filter(
		(template) =>
			template.organization_id === project.organization_id &&
			template.agents_allowed &&
			!template.deprecated &&
			!attached.some((item) => item.id === template.id),
	);
	const defaultTemplateId =
		project.default_template?.template_id ?? noDefaultTemplateId;
	const isDefaultKnown =
		defaultTemplateId === noDefaultTemplateId ||
		attached.some((template) => template.id === defaultTemplateId);
	const hiddenCount = project.hidden_template_count;
	// The API omits a default the caller cannot read, so None may hide a
	// real default. Offer an explicit clear without naming the template.
	const mayHideDefault = !project.default_template && hiddenCount > 0;

	return (
		<Dialog open={open} onOpenChange={onOpenChange}>
			<DialogContent onCloseAutoFocus={onCloseAutoFocus}>
				<DialogHeader>
					<DialogTitle>Project templates</DialogTitle>
					<DialogDescription>
						Chats in this project create workspaces from the default template
						unless they give a reason to pick another one.
					</DialogDescription>
				</DialogHeader>
				<div className="flex flex-col gap-5 text-sm">
					{attached.length === 0 ? (
						<p className="m-0 text-content-secondary">
							No templates are attached to this project.
						</p>
					) : (
						<ul className="m-0 flex list-none flex-col gap-2 p-0">
							{attached.map((template) => (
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
									{canEdit && (
										<Button
											size="sm"
											variant="outline"
											disabled={isPending}
											aria-label={`Detach ${templateLabel(template)}`}
											onClick={() =>
												detachMutation.mutate({
													project,
													templateId: template.id,
												})
											}
										>
											Detach
										</Button>
									)}
								</li>
							))}
						</ul>
					)}
					{hiddenCount > 0 && (
						<p className="m-0 text-content-secondary">
							{hiddenCount === 1
								? "1 more attached template is hidden because you cannot access it."
								: `${hiddenCount} more attached templates are hidden because you cannot access them.`}
						</p>
					)}
					{canEdit && (
						<div className="flex flex-col gap-2">
							<Label htmlFor={attachId}>Attach a template</Label>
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
							{!attachable ? (
								!templatesQuery.error && <Loader />
							) : attachable.length === 0 ? (
								<p className="m-0 text-content-secondary">
									Every template you can attach is already attached.
								</p>
							) : (
								<div className="flex items-center gap-2">
									<Select
										value={selectedTemplateId}
										onValueChange={setSelectedTemplateId}
										disabled={isPending}
									>
										<SelectTrigger id={attachId} className="flex-1">
											<SelectValue placeholder="Choose a template" />
										</SelectTrigger>
										<SelectContent>
											{attachable.map((template) => (
												<SelectItem key={template.id} value={template.id}>
													{templateLabel(template)}
												</SelectItem>
											))}
										</SelectContent>
									</Select>
									<Button
										disabled={isPending || selectedTemplateId === ""}
										onClick={() =>
											attachMutation.mutate(
												{ project, templateId: selectedTemplateId },
												{ onSuccess: () => setSelectedTemplateId("") },
											)
										}
									>
										Attach
									</Button>
								</div>
							)}
						</div>
					)}
					<div className="flex items-start justify-between gap-4">
						<div className="flex flex-col gap-1">
							<Label htmlFor={limitId}>Limit chats to these templates</Label>
							<p className="m-0 text-xs text-content-secondary">
								When on, chats can only use the attached templates, and none
								when nothing is attached.
							</p>
						</div>
						<Switch
							id={limitId}
							checked={project.limit_templates}
							disabled={!canEdit || isPending}
							onCheckedChange={(checked) =>
								update({ limit_templates: checked })
							}
						/>
					</div>
					<div className="flex flex-col gap-2">
						<Label htmlFor={defaultId}>Default template</Label>
						<Select
							value={defaultTemplateId}
							disabled={!canEdit || isPending}
							onValueChange={(templateId) =>
								update({ default_template: { template_id: templateId } })
							}
						>
							<SelectTrigger id={defaultId}>
								<SelectValue />
							</SelectTrigger>
							<SelectContent>
								<SelectItem value={noDefaultTemplateId}>None</SelectItem>
								{!isDefaultKnown && (
									<SelectItem value={defaultTemplateId}>
										Unavailable template
									</SelectItem>
								)}
								{attached.map((template) => (
									<SelectItem key={template.id} value={template.id}>
										{templateLabel(template)}
									</SelectItem>
								))}
							</SelectContent>
						</Select>
						<p className="m-0 text-xs text-content-secondary">
							Changing the default template clears the default preset and
							parameters set for the old one.
						</p>
						{canEdit && mayHideDefault && (
							<div className="flex items-center justify-between gap-4">
								<p className="m-0 text-xs text-content-secondary">
									A template you cannot access may be the default.
								</p>
								<Button
									size="sm"
									variant="outline"
									disabled={isPending}
									onClick={() =>
										update({
											default_template: { template_id: noDefaultTemplateId },
										})
									}
								>
									Clear default
								</Button>
							</div>
						)}
					</div>
					{!canEdit && (
						<p className="m-0 text-content-secondary">
							You need edit access to this project to change its templates.
						</p>
					)}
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

/**
 * Returns the project details panel's templates row and dialog, or nothing
 * when the fork-project-templates experiment is off.
 */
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
