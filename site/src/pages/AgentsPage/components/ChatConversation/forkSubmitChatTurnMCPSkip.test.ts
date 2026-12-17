import { describe, expect, it, vi } from "vitest";
import {
	MockChatMessage,
	MockChatQueuedMessage,
} from "#/testHelpers/chatEntities";
import { createChatStore } from "./chatStore";
import { type SubmitChatTurnParams, submitChatTurn } from "./submitChatTurn";

const model = {
	id: "model-1",
	provider: "openai",
	model: "gpt-4o",
	displayName: "GPT-4o",
};

const buildParams = (
	overrides: Partial<SubmitChatTurnParams>,
): SubmitChatTurnParams => {
	const store = createChatStore();
	store.seed({
		messages: [{ ...MockChatMessage, id: 5, model_config_id: model.id }],
		queued_messages: [{ ...MockChatQueuedMessage, id: 7 }],
		has_more: false,
		snapshot_version: 1,
	});
	store.applyServerChatStatus("waiting");
	return {
		message: "Summarize my open PRs",
		isSubmissionPending: false,
		hasModelOptions: true,
		isEditReasoningEffortDirtyRef: { current: false },
		isEditModelDirtyRef: { current: false },
		personalSkills: [],
		organizationSkills: [],
		projectSkills: [],
		workspaceSkills: [],
		compact: vi.fn(),
		clearChatContext: vi.fn(),
		store,
		agentId: "chat-1",
		clearChatErrorReason: vi.fn(),
		effectiveSelectedModel: model.id,
		modelOptions: [model],
		effectiveReasoningEffort: undefined,
		mcpServerIds: ["mcp-github", "mcp-linear"],
		editMessage: vi.fn().mockResolvedValue(undefined),
		saveQueuedMessage: vi.fn().mockResolvedValue(undefined),
		sendMessage: vi.fn().mockResolvedValue({ queued: false }),
		onRequestError: vi.fn(),
		invalidateChat: vi.fn(),
		scrollToEnd: vi.fn(),
		setCachedChatPlanMode: vi.fn(),
		...overrides,
	};
};

// Each case returns the request body that submitChatTurn sent.
const paths = [
	{
		name: "a send",
		run: async (forkSkipMCPServerIds?: readonly string[]) => {
			const sendMessage = vi.fn().mockResolvedValue({ queued: false });
			await submitChatTurn(buildParams({ sendMessage, forkSkipMCPServerIds }));
			return sendMessage.mock.calls[0][0];
		},
	},
	{
		name: "a history edit",
		run: async (forkSkipMCPServerIds?: readonly string[]) => {
			const editMessage = vi.fn().mockResolvedValue(undefined);
			await submitChatTurn(
				buildParams({
					editingTarget: { kind: "history", id: 5 },
					editMessage,
					forkSkipMCPServerIds,
				}),
			);
			return editMessage.mock.calls[0][0].req;
		},
	},
	{
		name: "a queued edit",
		run: async (forkSkipMCPServerIds?: readonly string[]) => {
			const saveQueuedMessage = vi.fn().mockResolvedValue(undefined);
			await submitChatTurn(
				buildParams({
					editingTarget: { kind: "queued", id: 7 },
					saveQueuedMessage,
					forkSkipMCPServerIds,
				}),
			);
			return saveQueuedMessage.mock.calls[0][1];
		},
	},
];

describe("submitChatTurn with skipped MCP servers", () => {
	it.each(paths)("names the skipped servers in $name", async ({ run }) => {
		const request = await run(["mcp-github"]);
		expect(request.fork_skip_mcp_server_ids).toEqual(["mcp-github"]);
	});

	it.each(paths)(
		"leaves the field out of $name that skips nothing",
		async ({ run }) => {
			expect(await run(undefined)).not.toHaveProperty(
				"fork_skip_mcp_server_ids",
			);
			expect(await run([])).not.toHaveProperty("fork_skip_mcp_server_ids");
		},
	);

	it("keeps the selection on a send that skips a server", async () => {
		const sendMessage = vi.fn().mockResolvedValue({ queued: false });
		await submitChatTurn(
			buildParams({ sendMessage, forkSkipMCPServerIds: ["mcp-github"] }),
		);
		expect(sendMessage.mock.calls[0][0].mcp_server_ids).toEqual([
			"mcp-github",
			"mcp-linear",
		]);
	});
});
