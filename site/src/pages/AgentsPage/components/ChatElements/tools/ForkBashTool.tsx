import {
	ForkCallNote,
	ForkNestedCalls,
} from "../../ChatConversation/ForkNestedCalls";
import { ExecuteTool } from "./ExecuteTool";
import { getForkBashRenderData } from "./forkBashRenderData";
import type { ForkToolRendererProps } from "./forkToolRenderers";
import { ToolResultMedia } from "./ToolResultMedia";
import { asString, parseArgs } from "./utils";

/**
 * Renders the bash tool of the server as a command that its description
 * labels. A client tool can also be named bash, so other arguments keep the
 * generic card.
 */
export const ForkBashToolRenderer: React.FC<ForkToolRendererProps> = ({
	fallback: Fallback,
	...props
}) => {
	const { args, status, isError } = props;
	const parsedArgs = parseArgs(args);
	const isCommand =
		typeof parsedArgs?.command === "string" &&
		// The description streams after the command.
		(typeof parsedArgs.description === "string" || status === "running");
	if (!isCommand) {
		return <Fallback {...props} />;
	}

	const data = getForkBashRenderData(
		args,
		props.result,
		props.isMedia === true,
	);
	const description = asString(parsedArgs.description).trim();
	return (
		<>
			<ExecuteTool
				command={data.command}
				transcriptBlocks={data.transcriptBlocks}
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
			{data.media && <ToolResultMedia media={data.media} />}
			{data.note && <ForkCallNote>{data.note}</ForkCallNote>}
			<ForkNestedCalls toolCallId={props.toolCallId} />
		</>
	);
};
