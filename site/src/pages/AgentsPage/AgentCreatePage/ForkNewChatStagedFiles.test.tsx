// This file is fork code for the fork-staged-attachments experiment.

import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import {
	afterEach,
	beforeAll,
	beforeEach,
	describe,
	expect,
	it,
	vi,
} from "vitest";
import { API } from "#/api/api";
import * as stagedApi from "#/api/forkStagedFiles";
import type * as TypesGen from "#/api/typesGenerated";
import { toast } from "#/components/Toaster/toast";
import { MockChat } from "#/testHelpers/chatEntities";
import {
	MockChatModelProviderDescriptor,
	MockDefaultChatModel,
	MockUnsetUserChatPersonalModelOverrides,
} from "#/testHelpers/chatModels";
import {
	MockUnsetChatProjectInstructions,
	MockUserPreferenceSettings,
	MockWorkspace,
	mockApiError,
} from "#/testHelpers/entities";
import { MockForkChatStagedFile } from "#/testHelpers/forkStagedFiles";
import { renderWithAuth } from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import AgentCreatePage from "./AgentCreatePage";

// AgentPageHeader needs the layout's outlet context.
vi.mock("../components/AgentPageHeader", () => ({
	AgentPageHeader: () => null,
}));

const enableExperiments = (...experiments: TypesGen.Experiment[]) => {
	server.use(
		http.get("/api/v2/experiments", () => HttpResponse.json(experiments)),
	);
};

const zip = () =>
	new File([new Uint8Array([0x50, 0x4b, 3, 4])], "bundle.zip", {
		type: "application/zip",
	});

// applyAccept stays on so the tests fail if the picker's accept attribute
// filters out the files that need a workspace.
const user = () => userEvent.setup({ applyAccept: true });

const renderPage = () =>
	renderWithAuth(<AgentCreatePage />, {
		path: "/agents",
		route: "/agents",
		extraRoutes: [{ path: "/agents/:agentId", element: <div /> }],
	});

const attach = async (file: File) => {
	await user().upload(
		await screen.findByTestId("chat-attachment-file-input"),
		file,
	);
};

const send = async (message: string) => {
	await user().click(
		await screen.findByRole("textbox", { name: "Chat message" }),
	);
	await user().paste(message);
	await clickSend();
};

const clickSend = async () => {
	const button = await screen.findByRole("button", { name: "Send" });
	await waitFor(() => expect(button).toBeEnabled());
	await user().click(button);
};

const stagedPart = (fileId: string): TypesGen.ChatInputPart => ({
	type: "fork-staged-file",
	file_id: fileId,
});

// Lexical reads selection geometry when text is pasted; jsdom has none.
beforeAll(() => {
	Object.defineProperty(Range.prototype, "getBoundingClientRect", {
		configurable: true,
		value: () => new DOMRect(0, 0, 1, 16),
	});
});

describe("AgentCreatePage staged files", () => {
	let events: string[];
	let chatCount: number;

	beforeEach(() => {
		enableExperiments("fork-staged-attachments");
		events = [];
		chatCount = 0;
		vi.spyOn(API.experimental, "getChats").mockResolvedValue([]);
		vi.spyOn(API.experimental, "getChatProjectInstructions").mockResolvedValue(
			MockUnsetChatProjectInstructions,
		);
		vi.spyOn(API.experimental, "getChatModels").mockResolvedValue({
			models: [MockDefaultChatModel],
			providers: [MockChatModelProviderDescriptor],
			unsupported_providers: [],
		});
		vi.spyOn(
			API.experimental,
			"getUserChatPersonalModelOverrides",
		).mockResolvedValue(MockUnsetUserChatPersonalModelOverrides);
		vi.spyOn(API.experimental, "getMCPServerConfigs").mockResolvedValue([]);
		vi.spyOn(API, "getAIProviders").mockResolvedValue([]);
		vi.spyOn(API, "getUserPreferenceSettings").mockResolvedValue(
			MockUserPreferenceSettings,
		);
		vi.spyOn(API.experimental, "createChat").mockImplementation(async () => {
			chatCount++;
			const id = `chat-${chatCount}`;
			events.push(`create:${id}`);
			return { ...MockChat, id };
		});
		vi.spyOn(API.experimental, "createChatMessage").mockImplementation(
			async (chatId) => {
				events.push(`send:${chatId}`);
				return { queued: false };
			},
		);
		vi.spyOn(API.experimental, "updateChat").mockImplementation(
			async (chatId) => {
				events.push(`archive:${chatId}`);
			},
		);
		vi.spyOn(toast, "error");
	});

	afterEach(() => {
		vi.restoreAllMocks();
		localStorage.clear();
	});

	it("stages a file for the new chat and sends its ID with the first message", async () => {
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockImplementation(async (chatId, file) => {
				events.push(`stage:${chatId}:${file.name}`);
				return { ...MockForkChatStagedFile, id: "staged-1", chat_id: chatId };
			});

		renderPage();
		await attach(zip());
		await send("inspect this archive");

		await waitFor(() => expect(events).toContain("send:chat-1"));
		expect(events).toEqual([
			"create:chat-1",
			"stage:chat-1:bundle.zip",
			"send:chat-1",
		]);
		expect(API.experimental.createChat).toHaveBeenCalledWith(
			expect.objectContaining({ content: [] }),
		);
		expect(API.experimental.createChatMessage).toHaveBeenCalledWith(
			"chat-1",
			expect.objectContaining({
				content: [
					{ type: "text", text: "inspect this archive" },
					stagedPart("staged-1"),
				],
			}),
		);
		expect(upload.mock.calls[0][2].uploadId).toEqual(expect.any(String));
	});

	it("archives the chat on a refused file and stages again on the next submit", async () => {
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockRejectedValueOnce(
				mockApiError({ status: 413, message: "File too large." }),
			)
			.mockImplementation(async (chatId) => ({
				...MockForkChatStagedFile,
				id: "staged-2",
				chat_id: chatId,
			}));

		renderPage();
		await attach(zip());
		await send("inspect this archive");

		await waitFor(() => expect(events).toContain("archive:chat-1"));
		expect(API.experimental.updateChat).toHaveBeenCalledWith("chat-1", {
			archived: true,
		});
		expect(API.experimental.createChatMessage).not.toHaveBeenCalled();

		await user().click(
			await screen.findByRole("button", { name: "Retry bundle.zip" }),
		);
		await clickSend();

		await waitFor(() => expect(events).toContain("send:chat-2"));
		expect(upload).toHaveBeenCalledTimes(2);
		expect(upload.mock.calls.map((call) => call[0])).toEqual([
			"chat-1",
			"chat-2",
		]);
		expect(upload.mock.calls[1][2].uploadId).not.toBe(
			upload.mock.calls[0][2].uploadId,
		);
		expect(API.experimental.createChatMessage).toHaveBeenCalledTimes(1);
		expect(API.experimental.createChatMessage).toHaveBeenCalledWith(
			"chat-2",
			expect.objectContaining({
				content: [
					{ type: "text", text: "inspect this archive" },
					stagedPart("staged-2"),
				],
			}),
		);
	});

	it("cancels a file removed during the submit and leaves it out of the message", async () => {
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockImplementation(
				(_chatId, _file, { signal }) =>
					new Promise((_resolve, reject) => {
						signal?.addEventListener("abort", () =>
							reject(new DOMException("Aborted", "AbortError")),
						);
					}),
			);
		const cancel = vi
			.spyOn(stagedApi, "cancelForkChatStagedFileUpload")
			.mockResolvedValue();

		renderPage();
		await attach(zip());
		await send("inspect this archive");
		await waitFor(() => expect(upload).toHaveBeenCalledOnce());
		await user().click(
			await screen.findByRole("button", { name: "Remove bundle.zip" }),
		);

		await waitFor(() => expect(events).toContain("send:chat-1"));
		expect(cancel).toHaveBeenCalledWith(
			"chat-1",
			upload.mock.calls[0][2].uploadId,
		);
		expect(API.experimental.createChatMessage).toHaveBeenCalledWith(
			"chat-1",
			expect.objectContaining({
				content: [{ type: "text", text: "inspect this archive" }],
			}),
		);
	});

	it("does not stage while the experiment is off", async () => {
		enableExperiments();
		const upload = vi.spyOn(stagedApi, "uploadForkChatStagedFile");

		renderPage();
		await screen.findByRole("textbox", { name: "Chat message" });
		await attach(zip());

		expect(toast.error).toHaveBeenCalled();
		expect(upload).not.toHaveBeenCalled();
	});

	it("uploads straight to a connected workspace", async () => {
		localStorage.setItem("agents.selected-workspace-id", MockWorkspace.id);
		server.use(
			http.get("/api/v2/workspaces", () =>
				HttpResponse.json({ workspaces: [MockWorkspace], count: 1 }),
			),
		);
		const upload = vi.spyOn(stagedApi, "uploadForkChatStagedFile");
		const workspaceUpload = vi
			.spyOn(API.experimental, "uploadChatWorkspaceFile")
			.mockResolvedValue({
				path: "/home/coder/bundle.zip",
				name: "bundle.zip",
				size: 4,
				media_type: "application/zip",
				workspace_id: MockWorkspace.id,
			});

		renderPage();
		await screen.findAllByText(MockWorkspace.name);
		await attach(zip());
		await send("inspect this archive");

		await waitFor(() => expect(events).toContain("send:chat-1"));
		expect(workspaceUpload).toHaveBeenCalledOnce();
		expect(upload).not.toHaveBeenCalled();
	});

	it("keeps an inline image on the attachment path", async () => {
		const upload = vi.spyOn(stagedApi, "uploadForkChatStagedFile");
		const uploadChatFile = vi
			.spyOn(API.experimental, "uploadChatFile")
			.mockResolvedValue({ id: "inline-image" });
		// The composer warms the browser cache with the uploaded file.
		vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response());

		renderPage();
		await attach(new File(["png"], "image.png", { type: "image/png" }));
		await send("describe this image");

		await waitFor(() => expect(events).toContain("create:chat-1"));
		expect(uploadChatFile).toHaveBeenCalledOnce();
		expect(upload).not.toHaveBeenCalled();
		expect(API.experimental.createChat).toHaveBeenCalledWith(
			expect.objectContaining({
				content: expect.arrayContaining([
					expect.objectContaining({ type: "file", file_id: "inline-image" }),
				]),
			}),
		);
	});
});
