import type { ForkChatStagedFile } from "#/api/typesGenerated";

export const MockForkChatStagedFile: ForkChatStagedFile = {
	id: "staged-file-1",
	chat_id: "chat-1",
	name: "archive.zip",
	media_type: "application/zip",
	size_bytes: 3,
	received_bytes: 3,
	state: "staged",
	created_at: "2026-01-01T00:00:00Z",
	expires_at: "2026-01-02T00:00:00Z",
};
