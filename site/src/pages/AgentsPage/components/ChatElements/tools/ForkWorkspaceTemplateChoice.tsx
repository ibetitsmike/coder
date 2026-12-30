// This file is fork code: it adds the template and the reason for it to the
// create_workspace card.

import type React from "react";
import { clampContent } from "#/utils/text";
import { useForkExperiment } from "./forkToolUtils";
import { asString, parseArgs } from "./utils";

const maxReasonLength = 300;

const sourceLabels = new Map([
	["project_default", "Project default"],
	["chosen", "Chosen"],
]);

/**
 * Reads the template choice from a create_workspace result. The server adds it
 * only to a workspace that the call created under the project template policy.
 */
export const forkTemplateChoice = (
	result: unknown,
): { template: string; source: string; reason: string } | null => {
	const record = parseArgs(result);
	const source = sourceLabels.get(asString(record?.template_source));
	// The result has no name when the template is not attached to the project.
	const template = asString(record?.template_name || record?.template_id);
	if (!source || !template) {
		return null;
	}
	return {
		template,
		source,
		reason: clampContent(asString(record?.template_reason), maxReasonLength),
	};
};

/** Shows which template a new workspace uses and why. */
export const ForkWorkspaceTemplateChoice: React.FC<{ result: unknown }> = ({
	result,
}) => {
	const enabled = useForkExperiment("fork-project-templates");
	const choice = enabled ? forkTemplateChoice(result) : null;
	if (!choice) {
		return null;
	}
	return (
		<div className="mt-1.5 text-[13px] text-content-secondary wrap-anywhere">
			<div>
				Template: {choice.template} ({choice.source})
			</div>
			{choice.reason && <div>Reason: {choice.reason}</div>}
		</div>
	);
};
