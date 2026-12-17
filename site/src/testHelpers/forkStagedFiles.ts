import type { ChatMessage, ForkChatStagedFile } from "#/api/typesGenerated";
import { MockChatMessage } from "./chatEntities";

/**
 * A staged file whose bytes all arrived and that no message holds yet, so
 * the composer shows it as a removable chip.
 */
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

/** MockForkChatStagedFile once a sent message holds it and it waits. */
export const MockForkChatStagedFilePending: ForkChatStagedFile = {
	...MockForkChatStagedFile,
	state: "pending",
};

/** MockForkChatStagedFile once Coder copied it to the workspace. */
export const MockForkChatStagedFileDelivered: ForkChatStagedFile = {
	...MockForkChatStagedFile,
	state: "delivered",
	delivered_path: "/home/coder/.coder/chats/chat-1/files/archive.zip",
};

/** MockForkChatStagedFile after its copy to the workspace failed. */
export const MockForkChatStagedFileFailed: ForkChatStagedFile = {
	...MockForkChatStagedFile,
	state: "failed",
	error: "The workspace agent is not connected.",
};

/** A sent user message that holds MockForkChatStagedFile. */
export const MockForkStagedFileMessage: ChatMessage = {
	...MockChatMessage,
	chat_id: MockForkChatStagedFile.chat_id,
	content: [
		{ type: "text", text: "Unpack this archive." },
		{
			type: "fork-staged-file",
			name: MockForkChatStagedFile.name,
			file_id: MockForkChatStagedFile.id,
		},
	],
};
