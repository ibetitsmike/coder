// This file is fork code: what the fork-spawn-failures experiment reads from
// a spawn_agent call.

import { getSubagentChatId } from "./subagentDescriptor";
import { asNumber, asString, parseArgs, type ToolStatus } from "./utils";

/** The typed error of a failed spawn_agent call. */
export type ForkSpawnFailure = {
	/** One of the codes in fork_spawn_failures.go, or a newer one. */
	code: string;
	message: string;
	/** Whether the same call can succeed later. */
	retryable: boolean;
	nextStep: string;
	field: string;
	limit: number | undefined;
};

/** Returns undefined for a result without a typed error, such as a text error. */
export const parseForkSpawnFailure = (
	result: unknown,
): ForkSpawnFailure | undefined => {
	const record = parseArgs(result);
	const code = asString(record?.code).trim();
	const message = asString(record?.error).trim();
	if (!code || !message || typeof record?.retryable !== "boolean") {
		return undefined;
	}
	return {
		code,
		message,
		retryable: record.retryable,
		nextStep: asString(record.next_step).trim(),
		field: asString(record.field).trim(),
		limit: asNumber(record.limit),
	};
};

type SubagentCall = {
	name: string;
	status: ToolStatus;
	isError: boolean;
	args?: unknown;
	result?: unknown;
};

/**
 * Returns the chat that a subagent call names. With spawnFailures on, only a
 * successful spawn names its child: a chat_id in the arguments of a spawn is
 * whatever the model wrote.
 */
export const getForkSubagentChatId = (
	{ name, status, isError, args, result }: SubagentCall,
	spawnFailures: boolean,
): string => {
	if (!spawnFailures || name !== "spawn_agent") {
		return getSubagentChatId({ args, result });
	}
	return status === "completed" && !isError
		? getSubagentChatId({ result })
		: "";
};
