import { describe, expect, it } from "vitest";
import {
	getForkSubagentChatId,
	parseForkSpawnFailure,
} from "./forkSpawnFailure";

const childChatId = "6f1c2a4e-8b3d-4c5e-9f70-1a2b3c4d5e6f";

const mockCapacityFailure = {
	code: "capacity_exceeded",
	error: "this chat family has 3 live subagents and the maximum is 3",
	limit: 3,
	next_step:
		"Wait for a live child with wait_agent, then call spawn_agent again.",
	retryable: true,
};

describe("parseForkSpawnFailure", () => {
	it("parses the structured error of a failed spawn", () => {
		expect(parseForkSpawnFailure(mockCapacityFailure)).toEqual({
			code: "capacity_exceeded",
			message: "this chat family has 3 live subagents and the maximum is 3",
			nextStep:
				"Wait for a live child with wait_agent, then call spawn_agent again.",
			retryable: true,
			field: "",
			limit: 3,
			expected: [],
		});
	});

	it("parses the JSON text of a stored result", () => {
		const failure = parseForkSpawnFailure(
			JSON.stringify({
				code: "invalid_argument",
				error: "isolation is not one of the expected values",
				field: "isolation",
				expected: ["shared", "worktree", "workspace"],
				next_step: "Set isolation to one of the expected values.",
				retryable: false,
			}),
		);
		expect(failure?.field).toBe("isolation");
		expect(failure?.expected).toEqual(["shared", "worktree", "workspace"]);
		expect(failure?.limit).toBeNull();
		expect(failure?.retryable).toBe(false);
	});

	it("parses a permanent quota failure with its limit", () => {
		const failure = parseForkSpawnFailure({
			code: "quota_exceeded",
			error:
				"the chat owner's workspace quota is used up, so the child's workspace could not be built",
			field: "isolation",
			limit: 10,
			next_step:
				"Spawn with isolation shared or worktree, or ask the user to free workspace quota.",
			retryable: false,
		});
		expect(failure?.code).toBe("quota_exceeded");
		expect(failure?.field).toBe("isolation");
		expect(failure?.limit).toBe(10);
		expect(failure?.retryable).toBe(false);
	});

	it("returns null for the plain error of the experiment off", () => {
		expect(
			parseForkSpawnFailure({ error: "cannot create a child agent" }),
		).toBeNull();
		expect(parseForkSpawnFailure("cannot create a child agent")).toBeNull();
	});

	it("returns null when a required field is missing or mistyped", () => {
		const { retryable: _, ...withoutRetryable } = mockCapacityFailure;
		expect(parseForkSpawnFailure(withoutRetryable)).toBeNull();
		expect(
			parseForkSpawnFailure({ ...mockCapacityFailure, retryable: "true" }),
		).toBeNull();
		expect(
			parseForkSpawnFailure({ ...mockCapacityFailure, code: " " }),
		).toBeNull();
	});
});

describe("getForkSubagentChatId", () => {
	const failedSpawn = {
		spawnFailuresEnabled: true,
		name: "spawn_agent",
		isError: true,
		args: { prompt: "Go.", chat_id: childChatId },
		result: mockCapacityFailure,
	};

	it("ignores a chat_id in the args of a failed spawn", () => {
		expect(getForkSubagentChatId(failedSpawn)).toBe("");
	});

	it("ignores a chat_id in the args of a running spawn", () => {
		expect(
			getForkSubagentChatId({
				...failedSpawn,
				isError: false,
				result: undefined,
			}),
		).toBe("");
	});

	it("takes the chat_id from the result of a successful spawn", () => {
		expect(
			getForkSubagentChatId({
				...failedSpawn,
				isError: false,
				args: { prompt: "Go." },
				result: { chat_id: childChatId, status: "pending" },
			}),
		).toBe(childChatId);
	});

	it("keeps the upstream lookup with the experiment off", () => {
		expect(
			getForkSubagentChatId({ ...failedSpawn, spawnFailuresEnabled: false }),
		).toBe(childChatId);
	});

	it("keeps the upstream lookup for other subagent tools", () => {
		expect(
			getForkSubagentChatId({
				...failedSpawn,
				name: "wait_agent",
				result: { error: "timed out" },
			}),
		).toBe(childChatId);
	});
});
