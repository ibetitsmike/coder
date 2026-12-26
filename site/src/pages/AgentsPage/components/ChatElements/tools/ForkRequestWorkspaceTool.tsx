// This file is fork code: it renders the request_workspace tool of the
// fork-workspace-reuse experiment. ForkWorkspaceRequestDock takes the answer.

import type React from "react";
import type { ForkToolRendererProps } from "./forkToolRenderers";
import { ToolCall } from "./ToolCall";
import { asString, parseArgs } from "./utils";

export const ForkRequestWorkspaceToolRenderer: React.FC<
	ForkToolRendererProps
> = ({ fallback: Fallback, ...props }) => {
	const workspace = parseArgs(parseArgs(props.result)?.workspace);
	if (props.isError || !workspace) {
		return <Fallback {...props} />;
	}
	return (
		<ToolCall.Root className="w-full" status={props.status} hasContent={false}>
			<ToolCall.Header
				iconName="create_workspace"
				label={`Asked to use ${asString(workspace.owner)}/${asString(workspace.name)}`}
			/>
		</ToolCall.Root>
	);
};
