// This file is fork code for the fork-staged-attachments experiment.

import { act, screen, waitFor } from "@testing-library/react";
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
import { createDeferred } from "#/testHelpers/deferred";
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

const zip = (name = "bundle.zip") =>
	new File([new Uint8Array([0x50, 0x4b, 3, 4])], name, {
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

const attach = async (...files: File[]) => {
	await user().upload(
		await screen.findByTestId("chat-attachment-file-input"),
		files,
	);
};

const stagedFile = (chatId: string, file: File) => ({
	...MockForkChatStagedFile,
	id: `${chatId}:${file.name}`,
	chat_id: chatId,
});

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
		vi.spyOn(stagedApi, "cancelForkChatStagedFileUpload").mockImplementation(
			async (chatId, uploadId) => {
				events.push(`cancel:${chatId}:${uploadId}`);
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

	it("cancels a stored file removed while the next one uploads", async () => {
		const second = createDeferred<TypesGen.ForkChatStagedFile>();
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockImplementation(async (chatId, file) =>
				file.name === "a.zip" ? stagedFile(chatId, file) : second.promise,
			);

		renderPage();
		await attach(zip("a.zip"), zip("b.zip"));
		await send("inspect these archives");
		await waitFor(() => expect(upload).toHaveBeenCalledTimes(2));
		await user().click(
			await screen.findByRole("button", { name: "Remove a.zip" }),
		);
		const aUploadId = upload.mock.calls[0][2].uploadId;
		await waitFor(() => expect(events).toContain(`cancel:chat-1:${aUploadId}`));
		second.resolve(stagedFile("chat-1", zip("b.zip")));

		await waitFor(() => expect(events).toContain("send:chat-1"));
		expect(API.experimental.createChatMessage).toHaveBeenCalledOnce();
		expect(
			vi.mocked(API.experimental.createChatMessage).mock.calls[0][1].content,
		).toEqual([
			{ type: "text", text: "inspect these archives" },
			stagedPart("chat-1:b.zip"),
		]);
	});

	it("cancels every upload of a failed submit before the archive and retries once", async () => {
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockImplementation(async (chatId, file) => {
				if (chatId === "chat-1" && file.name === "b.zip") {
					throw mockApiError({ status: 500, message: "Upload failed." });
				}
				return stagedFile(chatId, file);
			});

		renderPage();
		await attach(zip("a.zip"), zip("b.zip"));
		await send("inspect these archives");

		await waitFor(() => expect(events).toContain("archive:chat-1"));
		const [aFirst, bFirst] = upload.mock.calls.map((call) => call[2].uploadId);
		expect(events).toEqual([
			"create:chat-1",
			`cancel:chat-1:${aFirst}`,
			`cancel:chat-1:${bFirst}`,
			"archive:chat-1",
		]);

		await user().click(
			await screen.findByRole("button", { name: "Retry b.zip" }),
		);
		await clickSend();

		await waitFor(() => expect(events).toContain("send:chat-2"));
		expect(upload.mock.calls.map((call) => [call[0], call[1].name])).toEqual([
			["chat-1", "a.zip"],
			["chat-1", "b.zip"],
			["chat-2", "a.zip"],
			["chat-2", "b.zip"],
		]);
		expect(API.experimental.createChatMessage).toHaveBeenCalledOnce();
		expect(API.experimental.createChatMessage).toHaveBeenCalledWith(
			"chat-2",
			expect.objectContaining({
				content: [
					{ type: "text", text: "inspect these archives" },
					stagedPart("chat-2:a.zip"),
					stagedPart("chat-2:b.zip"),
				],
			}),
		);
	});

	it("waits for the cancel of a removed file before the archive of a failed submit", async () => {
		const second = createDeferred<TypesGen.ForkChatStagedFile>();
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockImplementation(async (chatId, file) =>
				chatId === "chat-1" && file.name === "b.zip"
					? second.promise
					: stagedFile(chatId, file),
			);
		const aCancel = createDeferred<undefined>();
		vi.mocked(stagedApi.cancelForkChatStagedFileUpload).mockImplementation(
			async (chatId, uploadId) => {
				events.push(`cancel:${chatId}:${uploadId}`);
				if (uploadId === upload.mock.calls[0][2].uploadId) {
					await aCancel.promise;
					events.push("cancel-settled");
				}
			},
		);

		renderPage();
		await attach(zip("a.zip"), zip("b.zip"));
		await send("inspect these archives");
		await waitFor(() => expect(upload).toHaveBeenCalledTimes(2));
		await user().click(
			await screen.findByRole("button", { name: "Remove a.zip" }),
		);
		const [aUploadId, bUploadId] = upload.mock.calls.map(
			(call) => call[2].uploadId,
		);
		await waitFor(() => expect(events).toContain(`cancel:chat-1:${aUploadId}`));
		second.reject(mockApiError({ status: 500, message: "Upload failed." }));
		await waitFor(() => expect(events).toContain(`cancel:chat-1:${bUploadId}`));
		await screen.findByRole("button", { name: "Retry b.zip" });

		expect(API.experimental.updateChat).not.toHaveBeenCalled();
		aCancel.resolve(undefined);
		await waitFor(() => expect(events).toContain("archive:chat-1"));
		expect(events).toEqual([
			"create:chat-1",
			`cancel:chat-1:${aUploadId}`,
			`cancel:chat-1:${bUploadId}`,
			"cancel-settled",
			"archive:chat-1",
		]);

		await user().click(
			await screen.findByRole("button", { name: "Retry b.zip" }),
		);
		await clickSend();

		await waitFor(() => expect(events).toContain("send:chat-2"));
		expect(upload.mock.calls.map((call) => [call[0], call[1].name])).toEqual([
			["chat-1", "a.zip"],
			["chat-1", "b.zip"],
			["chat-2", "b.zip"],
		]);
		expect(API.experimental.createChatMessage).toHaveBeenCalledOnce();
		expect(
			vi.mocked(API.experimental.createChatMessage).mock.calls[0][1].content,
		).toEqual([
			{ type: "text", text: "inspect these archives" },
			stagedPart("chat-2:b.zip"),
		]);
	});

	it("stops the staging when the user leaves the page and keeps them there", async () => {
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

		const { router } = renderPage();
		await attach(zip("a.zip"), zip("b.zip"));
		await send("inspect these archives");
		await waitFor(() => expect(upload).toHaveBeenCalledOnce());
		await act(() => router.navigate("/agents/elsewhere"));

		await waitFor(() => expect(events).toContain("archive:chat-1"));
		expect(events).toEqual([
			"create:chat-1",
			`cancel:chat-1:${upload.mock.calls[0][2].uploadId}`,
			"archive:chat-1",
		]);
		expect(upload).toHaveBeenCalledOnce();
		expect(API.experimental.createChatMessage).not.toHaveBeenCalled();
		expect(router.state.location.pathname).toBe("/agents/elsewhere");
		expect(toast.error).not.toHaveBeenCalled();
	});

	it("cancels a file whose upload finished after the user left the page", async () => {
		const first = createDeferred<TypesGen.ForkChatStagedFile>();
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockImplementation(() => first.promise);

		const { router } = renderPage();
		await attach(zip("a.zip"), zip("b.zip"));
		await send("inspect these archives");
		await waitFor(() => expect(upload).toHaveBeenCalledOnce());
		await act(() => router.navigate("/agents/elsewhere"));
		expect(upload.mock.calls[0][2].signal?.aborted).toBe(true);
		first.resolve(stagedFile("chat-1", zip("a.zip")));

		await waitFor(() => expect(events).toContain("archive:chat-1"));
		expect(events).toEqual([
			"create:chat-1",
			`cancel:chat-1:${upload.mock.calls[0][2].uploadId}`,
			"archive:chat-1",
		]);
		expect(upload).toHaveBeenCalledOnce();
		expect(API.experimental.createChatMessage).not.toHaveBeenCalled();
		expect(router.state.location.pathname).toBe("/agents/elsewhere");
		expect(toast.error).not.toHaveBeenCalled();
	});

	it("archives a chat created after the user left the page without staging", async () => {
		const created = createDeferred<TypesGen.Chat>();
		vi.mocked(API.experimental.createChat).mockImplementation(() => {
			events.push("create:chat-1");
			return created.promise;
		});
		const upload = vi.spyOn(stagedApi, "uploadForkChatStagedFile");

		const { router } = renderPage();
		await attach(zip("a.zip"));
		await send("inspect this archive");
		await waitFor(() => expect(events).toEqual(["create:chat-1"]));
		await act(() => router.navigate("/agents/elsewhere"));
		created.resolve({ ...MockChat, id: "chat-1" });

		await waitFor(() => expect(events).toContain("archive:chat-1"));
		expect(events).toEqual(["create:chat-1", "archive:chat-1"]);
		expect(upload).not.toHaveBeenCalled();
		expect(API.experimental.createChatMessage).not.toHaveBeenCalled();
		expect(router.state.location.pathname).toBe("/agents/elsewhere");
		expect(toast.error).not.toHaveBeenCalled();
	});

	it("opens the chat when the server took a first message whose response was lost", async () => {
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockImplementation(async (chatId, file) => stagedFile(chatId, file));
		vi.mocked(API.experimental.createChatMessage).mockImplementation(
			async (chatId) => {
				events.push(`send:${chatId}`);
				throw new Error("Network Error");
			},
		);
		const cancel = vi
			.mocked(stagedApi.cancelForkChatStagedFileUpload)
			.mockRejectedValue(mockApiError({ status: 409 }));
		vi.mocked(API.experimental.updateChat).mockRejectedValue(
			mockApiError({ status: 409 }),
		);

		const { router } = renderPage();
		await attach(zip());
		await send("inspect this archive");

		await waitFor(() =>
			expect(router.state.location.pathname).toBe("/agents/chat-1"),
		);
		expect(cancel).toHaveBeenCalledWith(
			"chat-1",
			upload.mock.calls[0][2].uploadId,
		);
		expect(API.experimental.updateChat).toHaveBeenCalledWith("chat-1", {
			archived: true,
		});
		expect(API.experimental.createChat).toHaveBeenCalledOnce();
		expect(API.experimental.createChatMessage).toHaveBeenCalledOnce();
		expect(upload).toHaveBeenCalledOnce();
		expect(toast.error).not.toHaveBeenCalled();
	});

	it("leaves out a staged file removed while a workspace file uploads", async () => {
		server.use(
			http.get("/api/v2/workspaces", () =>
				HttpResponse.json({ workspaces: [MockWorkspace], count: 1 }),
			),
		);
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockImplementation(async (chatId, file) => stagedFile(chatId, file));
		const workspaceFile =
			createDeferred<TypesGen.UploadChatWorkspaceFileResponse>();
		const workspaceUpload = vi
			.spyOn(API.experimental, "uploadChatWorkspaceFile")
			.mockReturnValue(workspaceFile.promise);

		renderPage();
		await attach(zip("a.zip"));
		await user().click(
			await screen.findByRole("button", { name: "More options" }),
		);
		await user().click(
			await screen.findByRole("button", { name: "Attach workspace" }),
		);
		await user().click(
			await screen.findByRole("option", {
				name: new RegExp(MockWorkspace.name),
			}),
		);
		await attach(zip("w.zip"));
		await send("inspect these archives");
		await waitFor(() => expect(workspaceUpload).toHaveBeenCalledOnce());
		await user().click(
			await screen.findByRole("button", { name: "Remove a.zip" }),
		);
		const aUploadId = upload.mock.calls[0][2].uploadId;
		await waitFor(() => expect(events).toContain(`cancel:chat-1:${aUploadId}`));
		workspaceFile.resolve({
			path: "/home/coder/w.zip",
			name: "w.zip",
			size: 4,
			media_type: "application/zip",
			workspace_id: MockWorkspace.id,
		});

		await waitFor(() => expect(events).toContain("send:chat-1"));
		expect(
			vi.mocked(API.experimental.createChatMessage).mock.calls[0][1].content,
		).toEqual([
			{ type: "text", text: "inspect these archives" },
			expect.objectContaining({
				type: "workspace-file-reference",
				workspace_file_path: "/home/coder/w.zip",
			}),
		]);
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
