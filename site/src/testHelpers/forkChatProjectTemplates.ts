// This file is fork code: mocks for the fork-project-templates experiment.

import type { ChatProject } from "#/api/typesGenerated";
import { MockChatProject } from "./entities";

/** Its only visible template, Docker, is also its default. */
export const MockChatProjectWithTemplates: ChatProject = {
	...MockChatProject,
	limit_templates: true,
	templates: [
		{
			id: "docker-template",
			name: "docker",
			display_name: "Docker",
			icon: "/icon/docker.svg",
		},
	],
	hidden_template_count: 2,
	default_template: { template_id: "docker-template" },
};
