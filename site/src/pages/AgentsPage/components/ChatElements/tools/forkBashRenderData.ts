import { getExecuteRenderData } from "./toolVisibility";
import {
	asRecord,
	formatResultOutput,
	parseJSON,
	parseMediaToolResult,
} from "./utils";

/** What the bash card shows of a call: its command, its output and its image. */
export const getForkBashRenderData = (
	args: unknown,
	rawResult: unknown,
	isMedia: boolean,
) => {
	// An image that a tool returned holds the result of the command as text.
	const media = isMedia ? parseMediaToolResult(rawResult) : null;
	const result = media ? (parseJSON(media.text) ?? media.text) : rawResult;
	const data = getExecuteRenderData(args, result);
	// A command that ran one server tool has the result of that tool. Its own
	// result can have no output, as a command in the background does.
	const isCommandResult = typeof asRecord(result)?.exit_code === "number";
	const fallbackOutput =
		data.transcriptBlocks.length === 0 && !isCommandResult
			? formatResultOutput(result)
			: null;
	return {
		...data,
		transcriptBlocks: fallbackOutput
			? [{ kind: "output" as const, text: fallbackOutput }]
			: data.transcriptBlocks,
		media: media && { ...media, text: "" },
	};
};
