// This file is fork code: it renders the request_workspace tool of the
// fork-workspace-reuse experiment. ForkWorkspaceRequestDock takes the answer.

import type React from "react";
import type { ForkToolRendererProps } from "./forkToolRenderers";
import { ToolCall } from "./ToolCall";
import { asString, parseArgs } from "./utils";

export const ForkRequestWorkspaceToolRenderer: React.FC<
	ForkToolRendererProps
> = ({ fallback: Fallback, ...props }) => {
	const result = parseArgs(props.result);
	const workspace = parseArgs(result?.workspace);
	if (props.isError || !workspace) {
		return <Fallback {...props} />;
	}
	// The server attaches a workspace without a question when the user chose it.
	const action = result?.outcome === "attached" ? "Now uses" : "Asked to use";
	return (
		<ToolCall.Root className="w-full" status={props.status} hasContent={false}>
			<ToolCall.Header
				iconName="create_workspace"
				label={`${action} ${asString(workspace.owner)}/${asString(workspace.name)}`}
			/>
		</ToolCall.Root>
	);
};
