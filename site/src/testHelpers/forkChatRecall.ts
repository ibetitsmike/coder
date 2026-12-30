// This file is fork code: fixtures for the fork-chat-recall experiment.

import type {
	AIProvider,
	ForkChatRecallChat,
	ForkChatRecallExcerpt,
	ForkChatRecallSettings,
} from "#/api/typesGenerated";
import { MockAIProviderOpenAI } from "./entities";

export const MockEmbeddingProvider: AIProvider = {
	...MockAIProviderOpenAI,
	id: "0c0f6b0e-7d0e-4a3e-8f0a-5b8f6f1f3c01",
	type: "openai-compat",
	name: "local-models",
	display_name: "Local models",
	enabled: true,
};

export const MockForkChatRecallSettings: ForkChatRecallSettings = {
	ai_provider_id: MockEmbeddingProvider.id,
	embedding_model: "qwen3-embedding-0.6b",
};

export const MockForkChatRecallChat: ForkChatRecallChat = {
	chat_id: "2f0e8d8c-0f43-4a8b-9f55-6f0f5a0c1a01",
	title: "Move staging to the new cluster",
	updated_at: "2026-05-14T10:00:00Z",
	removed: false,
	excerpt_count: 12,
};

export const MockRemovedForkChatRecallChat: ForkChatRecallChat = {
	...MockForkChatRecallChat,
	chat_id: "2f0e8d8c-0f43-4a8b-9f55-6f0f5a0c1a02",
	title: "Salary review notes",
	removed: true,
	excerpt_count: 0,
};

export const MockForkChatRecallExcerpt: ForkChatRecallExcerpt = {
	id: 1,
	started_at: "2026-05-14T09:00:00Z",
	ended_at: "2026-05-14T09:05:00Z",
	content:
		"[user] Which cluster does staging use now?\n[assistant] Staging runs on heron since this morning.",
};
