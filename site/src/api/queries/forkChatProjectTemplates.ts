// This file is fork code: the fork-project-templates experiment's API.

import { mutationOptions, type QueryClient } from "react-query";
import { API, encodePathSegment } from "#/api/api";
import type { ChatProject } from "#/api/typesGenerated";
import { chatProjectsKey } from "./chatProjects";

type SetChatProjectTemplateVariables = {
	project: ChatProject;
	templateId: string;
	attached: boolean;
};

/** Attaches or detaches a template. Detaching the default also clears it. */
export const setChatProjectTemplate = (queryClient: QueryClient) =>
	mutationOptions({
		mutationFn: async (variables: SetChatProjectTemplateVariables) => {
			const { project, templateId, attached } = variables;
			await API.getAxiosInstance().request({
				method: attached ? "PUT" : "DELETE",
				url: `/api/experimental/organizations/${encodePathSegment(project.organization_id)}/chats/projects/${encodePathSegment(project.id)}/templates/${encodePathSegment(templateId)}`,
			});
		},
		onSettled: () =>
			queryClient.invalidateQueries({ queryKey: chatProjectsKey, exact: true }),
	});
