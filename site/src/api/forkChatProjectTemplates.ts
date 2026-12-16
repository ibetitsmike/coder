// This file is fork code: the fork-project-templates experiment's API calls
// live here so api.ts, an upstream file, stays unchanged.

import { API, encodePathSegment } from "./api";

const projectTemplatePath = (
	organizationId: string,
	projectId: string,
	templateId: string,
) =>
	`/api/experimental/organizations/${encodePathSegment(organizationId)}/chats/projects/${encodePathSegment(projectId)}/templates/${encodePathSegment(templateId)}`;

/** Attaches a template to a chat project. */
export const attachChatProjectTemplate = async (
	organizationId: string,
	projectId: string,
	templateId: string,
): Promise<void> => {
	await API.getAxiosInstance().put(
		projectTemplatePath(organizationId, projectId, templateId),
	);
};

/** Detaches a template from a chat project. */
export const detachChatProjectTemplate = async (
	organizationId: string,
	projectId: string,
	templateId: string,
): Promise<void> => {
	await API.getAxiosInstance().delete(
		projectTemplatePath(organizationId, projectId, templateId),
	);
};
