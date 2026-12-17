import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { API } from "#/api/api";
import type * as TypesGen from "#/api/typesGenerated";
import { MockChat, MockMCPServerConfig } from "#/testHelpers/chatEntities";
import {
	MockChatModelProviderDescriptor,
	MockDefaultChatModel,
	MockUnsetUserChatPersonalModelOverrides,
} from "#/testHelpers/chatModels";
import { MockUserPreferenceSettings } from "#/testHelpers/entities";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import AgentCreatePage from "./AgentCreatePage";

// AgentPageHeader needs the layout's outlet context.
vi.mock("../components/AgentPageHeader", () => ({
	AgentPageHeader: () => null,
}));

const mockGitHub: TypesGen.MCPServerConfig = {
	...MockMCPServerConfig,
	id: "mcp-github",
	display_name: "GitHub",
	availability: "default_on",
	auth_type: "oauth2",
	auth_connected: false,
};

const mockPageQueries = () => {
	server.use(
		http.get("/api/v2/experiments", () =>
			HttpResponse.json(["fork-mcp-availability"]),
		),
	);
	vi.spyOn(API.experimental, "getChats").mockResolvedValue([]);
	vi.spyOn(API.experimental, "getChatModels").mockResolvedValue({
		models: [MockDefaultChatModel],
		providers: [MockChatModelProviderDescriptor],
		unsupported_providers: [],
	});
	vi.spyOn(
		API.experimental,
		"getUserChatPersonalModelOverrides",
	).mockResolvedValue(MockUnsetUserChatPersonalModelOverrides);
	vi.spyOn(API.experimental, "getMCPServerConfigs").mockResolvedValue([
		mockGitHub,
	]);
	vi.spyOn(API, "getAIProviders").mockResolvedValue([]);
	vi.spyOn(API, "getUserPreferenceSettings").mockResolvedValue(
		MockUserPreferenceSettings,
	);
	return vi
		.spyOn(API.experimental, "createChat")
		.mockResolvedValue({ ...MockChat, id: "new-chat-id" });
};

// Lexical reads selection geometry when text is pasted; jsdom has none.
beforeAll(() => {
	Object.defineProperty(Range.prototype, "getBoundingClientRect", {
		configurable: true,
		value: () => new DOMRect(0, 0, 1, 16),
	});
});

afterEach(() => {
	vi.restoreAllMocks();
	localStorage.clear();
});

describe("AgentCreatePage MCP skip (fork #604)", () => {
	it("creates the chat without a signed-out server for the first turn", async () => {
		const createChat = mockPageQueries();
		const user = userEvent.setup();

		renderWithAuth(<AgentCreatePage />, {
			path: "/agents",
			route: "/agents",
			extraRoutes: [{ path: "/agents/:agentId", element: null }],
		});

		await user.click(
			await screen.findByRole("textbox", { name: "Chat message" }),
		);
		await user.paste("Plan the launch");
		const sendButton = await screen.findByRole("button", { name: "Send" });
		await waitFor(() => expect(sendButton).toBeEnabled());
		await user.click(sendButton);

		await user.click(
			await screen.findByRole("button", { name: "Send without it" }),
		);

		await waitFor(() => expect(createChat).toHaveBeenCalledTimes(1));
		expect(createChat.mock.calls[0][0]).toMatchObject({
			mcp_server_ids: [mockGitHub.id],
			fork_skip_mcp_server_ids: [mockGitHub.id],
		});
	});
});
