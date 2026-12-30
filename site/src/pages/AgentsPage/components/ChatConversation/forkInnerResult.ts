import { asRecord, asString } from "../ChatElements/runtimeTypeUtils";
import type { MergedTool } from "./types";

/**
 * A live delta, or a result that only the user sees, keeps the name of the
 * tool that the bash call ran. It belongs to the card of that tool, so the
 * bash call keeps only its error.
 */
export const splitForkInnerResult = (
	tool: MergedTool,
	resultName: string | undefined,
): MergedTool => {
	if (
		tool.name !== "bash" ||
		!resultName ||
		resultName === "bash" ||
		// A part without a name.
		resultName === "Tool"
	) {
		return tool;
	}
	const { result, reasoning, status, isError } = tool;
	const error = asString(asRecord(result)?.error);
	return {
		...tool,
		result: error ? { error } : undefined,
		reasoning: undefined,
		forkInnerResult: { name: resultName, result, reasoning, status, isError },
	};
};

/** What the nested call shows of it: live output only while the call runs. */
export const getForkInnerFields = (
	call: MergedTool,
	bash: MergedTool,
): Partial<Pick<MergedTool, "result" | "reasoning" | "status" | "isError">> => {
	const inner = bash.forkInnerResult;
	const isRunning = call.status === "running";
	if (inner?.name !== call.name || (!isRunning && inner.status === "running")) {
		return {};
	}
	const { result, reasoning, status, isError } = inner;
	return {
		result,
		reasoning,
		...(isRunning ? { status, isError } : {}),
	};
};
