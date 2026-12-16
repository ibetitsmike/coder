// This file is fork code: mutations for the fork-project-templates experiment.

import { mutationOptions, type QueryClient } from "react-query";
import {
	attachChatProjectTemplate,
	detachChatProjectTemplate,
} from "#/api/forkChatProjectTemplates";
import type { ChatProject } from "#/api/typesGenerated";
import { chatProjectsKey } from "./chatProjects";

type ProjectTemplateVariables = {
	project: ChatProject;
	templateId: string;
};

const invalidateProjects = (queryClient: QueryClient) =>
	queryClient.invalidateQueries({ queryKey: chatProjectsKey, exact: true });

export const attachChatProjectTemplateMutation = (queryClient: QueryClient) =>
	mutationOptions({
		mutationFn: ({ project, templateId }: ProjectTemplateVariables) =>
			attachChatProjectTemplate(
				project.organization_id,
				project.id,
				templateId,
			),
		onSettled: () => invalidateProjects(queryClient),
	});

/** Detaching the project's default template also clears the default. */
export const detachChatProjectTemplateMutation = (queryClient: QueryClient) =>
	mutationOptions({
		mutationFn: ({ project, templateId }: ProjectTemplateVariables) =>
			detachChatProjectTemplate(
				project.organization_id,
				project.id,
				templateId,
			),
		onSettled: () => invalidateProjects(queryClient),
	});
