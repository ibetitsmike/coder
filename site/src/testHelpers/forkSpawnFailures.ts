// The results of failed spawn_agent calls as chatd stores them with
// fork-spawn-failures on.

export const MockSpawnCapacityFailure = {
	code: "capacity_exceeded",
	error:
		"cannot create a child agent: this chat family has 1 live subagents and the maximum is 1",
	limit: 1,
	next_step:
		"Wait for a running child with wait_agent, then call spawn_agent again.",
	retryable: true,
};

export const MockSpawnInvalidArgumentFailure = {
	code: "invalid_argument",
	error: "isolation worktree needs a workspace; this chat has none",
	field: "isolation",
	next_step:
		"Fix the argument that the error names, then call spawn_agent again.",
	retryable: false,
};

export const MockSpawnQuotaFailure = {
	code: "quota_exceeded",
	error:
		"the chat owner's workspace quota is used up, so the child's workspace was not built",
	field: "isolation",
	next_step:
		"Spawn with isolation shared or worktree, or ask the user to free workspace quota.",
	retryable: false,
};
