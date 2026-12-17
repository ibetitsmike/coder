// This file is fork code: the fork-spawn-failures experiment's view of a
// failed spawn_agent call.

import { asString } from "../runtimeTypeUtils";
import { useForkExperiment } from "./forkToolUtils";
import { getSubagentChatId } from "./subagentDescriptor";
import { parseArgs, parseStringList } from "./utils";

/** The structured error of a failed spawn_agent call. */
export type ForkSpawnFailure = {
	code: string;
	message: string;
	nextStep: string;
	retryable: boolean;
	field: string;
	limit: number | null;
	expected: readonly string[];
};

/**
 * Parses the structured error that chatd returns for a failed spawn_agent
 * call, or returns null for any other result, such as the plain error text
 * chatd returns when the experiment is off.
 */
export const parseForkSpawnFailure = (
	result: unknown,
): ForkSpawnFailure | null => {
	const record = parseArgs(result);
	if (
		!record ||
		typeof record.code !== "string" ||
		typeof record.error !== "string" ||
		typeof record.next_step !== "string" ||
		typeof record.retryable !== "boolean"
	) {
		return null;
	}
	const code = record.code.trim();
	const message = record.error.trim();
	if (!code || !message) {
		return null;
	}
	return {
		code,
		message,
		nextStep: record.next_step.trim(),
		retryable: record.retryable,
		field: asString(record.field).trim(),
		limit: typeof record.limit === "number" ? record.limit : null,
		expected: parseStringList(record.expected) ?? [],
	};
};

/**
 * Returns the chat a subagent card links to. With the experiment on, only the
 * result of a successful spawn_agent call names its child; a chat_id in its
 * args is whatever the model sent.
 */
export const getForkSubagentChatId = ({
	spawnFailuresEnabled,
	name,
	isError,
	args,
	result,
}: {
	spawnFailuresEnabled: boolean;
	name: string;
	isError: boolean;
	args: unknown;
	result: unknown;
}): string => {
	if (!spawnFailuresEnabled || name !== "spawn_agent") {
		return getSubagentChatId({ args, result });
	}
	if (isError) {
		return "";
	}
	return asString(parseArgs(result)?.chat_id).trim();
};

/** The fork hook of Tool.tsx: getForkSubagentChatId with the experiment. */
export const useForkSubagentChatId = (
	props: Omit<
		Parameters<typeof getForkSubagentChatId>[0],
		"spawnFailuresEnabled"
	>,
): string => {
	const spawnFailuresEnabled = useForkExperiment("fork-spawn-failures");
	return getForkSubagentChatId({ ...props, spawnFailuresEnabled });
};
