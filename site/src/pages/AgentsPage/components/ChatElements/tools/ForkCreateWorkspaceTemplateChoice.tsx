// This file is fork code: the fork-project-templates experiment's template
// choice on the create_workspace card.

import type React from "react";
import { asString } from "./utils";

const sourceLabels: Partial<Record<string, string>> = {
	project_default: "Project default",
	override: "Override",
	chosen: "Chosen",
};

/**
 * The template choice create_workspace adds to a created result, or null when
 * the result has none.
 */
export const forkTemplateChoice = (result: Record<string, unknown> | null) => {
	const source = result && sourceLabels[asString(result.template_source)];
	if (!result || !source) {
		return null;
	}
	return {
		template:
			asString(result.template_display_name) ||
			asString(result.template_name) ||
			asString(result.template_id) ||
			"Unknown",
		source,
		reason: asString(result.template_reason),
	};
};

/** Shows the template a created workspace used and how it was chosen. */
export const ForkCreateWorkspaceTemplateChoice: React.FC<{
	result: Record<string, unknown> | null;
}> = ({ result }) => {
	const choice = forkTemplateChoice(result);
	if (!choice) {
		return null;
	}
	return (
		<dl className="m-0 mt-1.5 flex flex-col gap-0.5 text-xs text-content-secondary">
			<div className="flex gap-1.5">
				<dt>Template:</dt>
				<dd className="m-0 min-w-0 text-content-primary">
					{choice.template} ({choice.source})
				</dd>
			</div>
			{choice.reason && (
				<div className="flex gap-1.5">
					<dt>Reason:</dt>
					<dd className="m-0 min-w-0 whitespace-pre-wrap wrap-break-word text-content-primary">
						{choice.reason}
					</dd>
				</div>
			)}
		</dl>
	);
};
