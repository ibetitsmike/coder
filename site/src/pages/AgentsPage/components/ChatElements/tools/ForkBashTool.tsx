import { ForkNestedCalls } from "../../ChatConversation/ForkNestedCalls";
import { ExecuteTool } from "./ExecuteTool";
import type { ForkToolRendererProps } from "./forkToolRenderers";
import { getExecuteRenderData } from "./toolVisibility";
import { asString, formatResultOutput, parseArgs } from "./utils";

/**
 * Renders the bash tool of the server as a command that its description
 * labels. A client tool can also be named bash, so other arguments keep the
 * generic card.
 */
export const ForkBashToolRenderer: React.FC<ForkToolRendererProps> = ({
	fallback: Fallback,
	...props
}) => {
	const { args, result, status, isError } = props;
	const parsedArgs = parseArgs(args);
	const isCommand =
		typeof parsedArgs?.command === "string" &&
		// The description streams after the command.
		(typeof parsedArgs.description === "string" || status === "running");
	if (!isCommand) {
		return <Fallback {...props} />;
	}

	const data = getExecuteRenderData(args, result);
	const description = asString(parsedArgs.description).trim();
	// A command that ran one server tool has the result of that tool.
	const fallbackOutput =
		data.transcriptBlocks.length === 0 && data.durationMs === undefined
			? formatResultOutput(result)
			: null;
	return (
		<>
			<ExecuteTool
				command={data.command}
				transcriptBlocks={
					fallbackOutput
						? [{ kind: "output", text: fallbackOutput }]
						: data.transcriptBlocks
				}
				status={status}
				isError={isError}
				errorText={data.errorText}
				durationMs={data.durationMs}
				isBackgrounded={data.isBackgrounded}
				killedBySignal={props.killedBySignal}
				startedAt={props.startedAt}
				shellToolDisplayMode={props.shellToolDisplayMode}
				forkLabel={
					description && data.isBackgrounded
						? `${description} (in the background)`
						: description
				}
			/>
			<ForkNestedCalls toolCallId={props.toolCallId} />
		</>
	);
};
