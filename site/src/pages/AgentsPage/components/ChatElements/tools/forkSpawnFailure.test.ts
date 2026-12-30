import { describe, expect, it } from "vitest";
import {
	MockSpawnCapacityFailure,
	MockSpawnInvalidArgumentFailure,
} from "#/testHelpers/forkSpawnFailures";
import {
	getForkSubagentChatId,
	parseForkSpawnFailure,
} from "./forkSpawnFailure";

describe("parseForkSpawnFailure", () => {
	it("reads each field", () => {
		expect(parseForkSpawnFailure(MockSpawnCapacityFailure)).toEqual({
			code: "capacity_exceeded",
			message: MockSpawnCapacityFailure.error,
			retryable: true,
			nextStep: MockSpawnCapacityFailure.next_step,
			field: "",
			limit: 1,
		});
		expect(
			parseForkSpawnFailure(MockSpawnInvalidArgumentFailure),
		).toMatchObject({ retryable: false, field: "isolation", limit: undefined });
	});

	it("reads an unknown code", () => {
		expect(
			parseForkSpawnFailure({ code: "new", error: "text", retryable: false }),
		).toMatchObject({ code: "new", nextStep: "" });
	});

	it.each([
		["a text error", "cannot create a child agent"],
		["a stored text error", { error: "cannot create a child agent" }],
		["an error without a retryable", { code: "new", error: "text" }],
		// The journal cuts a message at 1024 bytes.
		["a cut error", { error: '{"code":"hook_denied","error":"no data' }],
	])("leaves %s to the plain error text", (_, result) => {
		expect(parseForkSpawnFailure(result)).toBeUndefined();
	});
});

describe("getForkSubagentChatId", () => {
	const mockSpawnCall = {
		name: "spawn_agent",
		status: "completed",
		isError: false,
		args: { chat_id: "argument" },
		result: { chat_id: "child" },
	} as const;

	it.each([
		["a finished spawn", mockSpawnCall, true, "child"],
		["a spawn that names no child", { ...mockSpawnCall, result: {} }, true, ""],
		["a failed spawn", { ...mockSpawnCall, isError: true }, true, ""],
		["a running spawn", { ...mockSpawnCall, status: "running" }, true, ""],
		[
			"the experiment off",
			{ ...mockSpawnCall, result: undefined },
			false,
			"argument",
		],
		[
			"another tool",
			{ ...mockSpawnCall, name: "wait_agent", result: undefined },
			true,
			"argument",
		],
	] as const)("returns the chat of %s", (_, call, spawnFailures, chatId) => {
		expect(getForkSubagentChatId(call, spawnFailures)).toBe(chatId);
	});
});
