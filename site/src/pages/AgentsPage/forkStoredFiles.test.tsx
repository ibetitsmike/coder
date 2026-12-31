import { act, fireEvent, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { useState } from "react";
import { QueryClientProvider } from "react-query";
import {
	afterEach,
	beforeEach,
	describe,
	expect,
	it,
	type MockInstance,
	vi,
} from "vitest";
import { API } from "#/api/api";
import type * as TypesGen from "#/api/typesGenerated";
import { MaxChatFileSizeBytes } from "#/api/typesGenerated";
import { toast } from "#/components/Toaster/toast";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { MockChat } from "#/testHelpers/chatEntities";
import {
	MockChatModelProviderDescriptor,
	MockDefaultChatModel,
	MockUnsetUserChatPersonalModelOverrides,
} from "#/testHelpers/chatModels";
import { createDeferred } from "#/testHelpers/deferred";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
	MockWorkspace,
	MockWorkspaceAgent,
	mockAxiosError,
} from "#/testHelpers/entities";
import { createMockFile } from "#/testHelpers/files";
import {
	createPreferenceSeededQueryClient,
	renderWithAuth,
} from "#/testHelpers/renderHelpers";
import { server } from "#/testHelpers/server";
import { AgentCreateForm } from "./components/AgentCreateForm";
import { createChatStore } from "./components/ChatConversation/chatStore";
import { getEditableContentPayload } from "./components/ChatConversation/messageParsing";
import { ChatPageInput } from "./components/ChatPageContent";
import { resetChatDraftAttachmentRegistryForTest } from "./hooks/useChatDraftAttachments";
import { persistedAttachmentsStorageKey } from "./hooks/useFileAttachments";
import { formatAgentAttachmentTooLargeError } from "./utils/fileAttachmentLimits";
import {
	canRetryUpload,
	chatFileUploadLimit,
	uploadForkChatFile,
} from "./utils/forkStoredFiles";

// jsdom cannot decode an image.
vi.mock("./utils/resizeImage", () => ({
	resizeImageToMaxBytes: () => Promise.resolve(null),
}));

const mib = 1024 * 1024;
const zip = () => createMockFile("bundle.zip", "application/zip", 2048);
const largeLog = () =>
	createMockFile("server.log", "text/plain", MaxChatFileSizeBytes + 1);
const mockStoredUpload: TypesGen.UploadChatFileResponse = {
	id: "file-1",
	stored_file_size: 2048,
};
const mockChat: TypesGen.Chat = {
	...MockChat,
	id: "chat-1",
	organization_id: MockDefaultOrganization.id,
};

const composers = ["new chat", "in chat"] as const;
type Composer = (typeof composers)[number];
type Options = {
	off?: boolean;
	workspace?: TypesGen.Workspace;
	sending?: boolean;
	editing?: readonly TypesGen.ChatFilePart[];
};

const renderComposer = (composer: Composer, options: Options = {}) => {
	const send = vi.fn().mockResolvedValue(undefined);
	const queryClient = createPreferenceSeededQueryClient();
	const { workspace, editing = [] } = options;
	const model = {
		id: MockDefaultChatModel.id,
		provider: "openai",
		model: MockDefaultChatModel.model,
		displayName: "Model",
	};
	const Harness: React.FC = () => {
		const [store] = useState(createChatStore);
		const [isEditing, setIsEditing] = useState(editing.length > 0);
		return composer === "new chat" ? (
			<AgentCreateForm
				onCreateChat={send}
				isCreating={false}
				createError={undefined}
				canCreateChat
				canConfigureAgentSetup={false}
				workspaceCount={1}
				workspaceOptions={workspace ? [workspace] : []}
				workspacesError={undefined}
				isWorkspacesLoading={false}
			/>
		) : (
			<ChatPageInput
				chat={{ ...mockChat, workspace_id: workspace?.id }}
				workspace={workspace}
				workspaceAgent={workspace && MockWorkspaceAgent}
				store={store}
				modelCatalog={undefined}
				onSend={send}
				onDeleteQueuedMessage={vi.fn()}
				onPromoteQueuedMessage={vi.fn()}
				onInterrupt={vi.fn()}
				isInputDisabled={false}
				isSubmissionPending={options.sending ?? false}
				compaction={{ onCompact: vi.fn(), isButtonPending: false }}
				isInterruptPending={false}
				hasModelOptions
				selectedModel={model.id}
				onModelChange={vi.fn()}
				modelOptions={[model]}
				modelSelectorPlaceholder="Select model"
				canConfigureAgentSetup={false}
				editingTarget={isEditing ? { kind: "history", id: 1 } : null}
				onCancelEdit={() => setIsEditing(false)}
				isReadOnly={false}
				onReasoningEffortChange={vi.fn()}
				unsupportedProviderNames={[]}
				onPlanModeToggle={vi.fn()}
				isModelCatalogLoading={false}
				inputRef={{ current: null }}
				initialValue="look at this"
				remountKey={0}
				onContentChange={vi.fn()}
				editingFileBlocks={editing}
				mcpServers={[]}
				selectedMCPServerIds={[]}
				onMCPSelectionChange={vi.fn()}
				isWorkspaceLoading={false}
				queuedMessageUnderEditID={null}
			/>
		);
	};
	if (workspace) {
		localStorage.setItem("agents.selected-workspace-id", workspace.id);
	}
	const view = renderWithAuth(
		<QueryClientProvider client={queryClient}>
			<DashboardContext.Provider
				value={{
					entitlements: MockEntitlements,
					experiments: options.off ? [] : ["fork-chat-stored-files"],
					appearance: MockAppearanceConfig,
					buildInfo: MockBuildInfo,
					organizations: [MockDefaultOrganization],
					showOrganizations: false,
					canViewOrganizationSettings: false,
				}}
			>
				<Harness />
			</DashboardContext.Provider>
		</QueryClientProvider>,
	);
	return { ...view, send };
};

const attach = async (file: File) =>
	fireEvent.change(await screen.findByTestId("chat-attachment-file-input"), {
		target: { files: [file] },
	});

const chip = (name: string) =>
	screen.findByRole("button", { name: `Remove ${name}` });

const clickSend = async (composer: Composer) => {
	if (composer === "new chat") {
		await userEvent.click(
			screen.getByRole("textbox", { name: "Chat message" }),
		);
		await userEvent.paste("look at this");
	}
	await userEvent.click(
		screen.getByRole("button", { name: /^(Send|Save edit)$/ }),
	);
};

/** The part of the sent payload that carries the stored file. */
const sentFile = (composer: Composer, name: string, mediaType: string) =>
	expect.objectContaining(
		composer === "new chat"
			? { fileIDs: ["file-1"] }
			: {
					attachments: [
						{ fileId: "file-1", mediaType, name, storedFileSize: 2048 },
					],
				},
	);

const setting = vi.fn<() => Response>();
let upload: MockInstance<typeof API.experimental.uploadChatFile>;
let workspaceUpload: MockInstance<
	typeof API.experimental.uploadChatWorkspaceFile
>;

beforeEach(() => {
	localStorage.clear();
	Range.prototype.getBoundingClientRect = () => new DOMRect(0, 0, 1, 16);
	setting.mockReset();
	setting.mockImplementation(() => HttpResponse.json({ max_bytes: 50 * mib }));
	server.use(
		http.get("/api/v2/chats/fork/config/stored-files", () => setting()),
	);
	vi.spyOn(API, "checkAuthorization").mockImplementation(async ({ checks }) =>
		Object.fromEntries(Object.keys(checks).map((key) => [key, true])),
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
	vi.spyOn(API.experimental, "getChatProjects").mockResolvedValue([]);
	vi.spyOn(API.experimental, "getMCPServerConfigs").mockResolvedValue([]);
	upload = vi
		.spyOn(API.experimental, "uploadChatFile")
		.mockResolvedValue(mockStoredUpload);
	workspaceUpload = vi
		.spyOn(API.experimental, "uploadChatWorkspaceFile")
		.mockRejectedValue(new Error("not under test"));
	vi.spyOn(toast, "error");
});

afterEach(() => {
	resetChatDraftAttachmentRegistryForTest();
	vi.restoreAllMocks();
	Reflect.deleteProperty(Range.prototype, "getBoundingClientRect");
});

const image = createMockFile("big.png", "image/png", 11 * mib);
const refused = mockAxiosError({ status: 413, message: "File too large." });

describe.each(composers)("stored files in the composer (%s)", (composer) => {
	it("changes nothing while the experiment is off", async () => {
		upload.mockResolvedValue({ id: "file-1" });
		renderComposer(composer, { off: true });

		await attach(zip());
		expect(toast.error).toHaveBeenCalledWith(
			`This file type is uploaded into the chat's workspace. ${
				composer === "new chat"
					? "Select a running workspace"
					: "Attach a running workspace to the chat"
			}, then try again.`,
		);
		await attach(largeLog());
		await chip("server.log");
		expect(upload).not.toHaveBeenCalled();

		const text = createMockFile("small.txt", "text/plain");
		await attach(text);
		await chip("small.txt");
		expect(upload.mock.calls).toEqual([[text, MockDefaultOrganization.id]]);
		expect(setting).not.toHaveBeenCalled();
	});

	const small = createMockFile("small.txt", "text/plain");
	it.each([
		["a zip", zip(), undefined, "chat"],
		["a large log", largeLog(), undefined, "chat"],
		["a zip with a workspace", zip(), MockWorkspace, "workspace"],
		["a large log with a workspace", largeLog(), MockWorkspace, "workspace"],
		["a readable file", small, MockWorkspace, "chat"],
		["a large image", image, MockWorkspace, "chat"],
	])("sends %s to the right place", async (_, file, workspace, target) => {
		const { send } = renderComposer(composer, { workspace });
		await attach(file);
		await chip(file.name);
		if (target === "chat") {
			await waitFor(() => expect(upload).toHaveBeenCalledOnce());
			expect(workspaceUpload).not.toHaveBeenCalled();
		} else if (composer === "in chat") {
			expect(workspaceUpload).toHaveBeenCalledOnce();
			expect(upload).not.toHaveBeenCalled();
		} else {
			// The page uploads to the workspace after it created the chat.
			await clickSend(composer);
			await waitFor(() => expect(send).toHaveBeenCalledOnce());
			expect(send.mock.calls[0][0]).toMatchObject({
				fileIDs: undefined,
				uploadWorkspaceFiles: expect.any(Function),
			});
			expect(upload).not.toHaveBeenCalled();
		}
		expect(toast.error).not.toHaveBeenCalled();
	});

	it("refuses a file over the limit of the setting before the upload", async () => {
		setting.mockImplementation(() =>
			HttpResponse.json({ max_bytes: 12 * mib }),
		);
		renderComposer(composer);
		await screen.findByTestId("chat-attachment-file-input");
		await waitFor(() => expect(setting).toHaveBeenCalled());
		await act(async () => {});

		await attach(createMockFile("big.zip", "application/zip", 13 * mib));
		await chip("big.zip");
		expect(upload).not.toHaveBeenCalled();
	});

	it("leaves a maximum below the inline limit to the server", async () => {
		setting.mockImplementation(() => HttpResponse.json({ max_bytes: mib }));
		renderComposer(composer);
		await screen.findByTestId("chat-attachment-file-input");
		await waitFor(() => expect(setting).toHaveBeenCalled());
		await act(async () => {});
		await attach(createMockFile("a.yaml", "application/yaml", 2 * mib));
		await waitFor(() => expect(upload).toHaveBeenCalledOnce());
	});

	it("uploads when the limit cannot be read", async () => {
		setting.mockImplementation(() => new Response(null, { status: 500 }));
		renderComposer(composer);
		await attach(createMockFile("big.zip", "application/zip", 60 * mib));
		await waitFor(() => expect(upload).toHaveBeenCalledOnce());
	});

	it("holds the send during an upload and cancels it on remove", async () => {
		upload.mockReturnValue(
			createDeferred<TypesGen.UploadChatFileResponse>().promise,
		);
		const { send } = renderComposer(composer);
		await attach(zip());
		await chip("bundle.zip");
		const config = upload.mock.calls[0][2];
		await userEvent.click(screen.getByRole("button", { name: "Send" }));
		expect(send).not.toHaveBeenCalled();

		await userEvent.click(await chip("bundle.zip"));
		expect(config?.signal?.aborted).toBe(true);
	});

	it("retries, and sends the file after a reload and a failed send", async () => {
		upload.mockRejectedValueOnce(new Error("Network Error"));
		const first = renderComposer(composer);
		const file = createMockFile("huge.zip", "application/zip", 11 * mib);
		await attach(file);
		await userEvent.click(
			await screen.findByRole("button", { name: "Retry upload of huge.zip" }),
		);
		await waitFor(() => expect(upload).toHaveBeenCalledTimes(2));
		await act(async () => {});
		first.unmount();
		resetChatDraftAttachmentRegistryForTest();

		const { send } = renderComposer(composer);
		await chip("huge.zip");
		send.mockRejectedValueOnce(new Error("The experiment is off."));
		await clickSend(composer);
		await waitFor(() => expect(send).toHaveBeenCalledOnce());
		await clickSend(composer);
		await waitFor(() => expect(send).toHaveBeenCalledTimes(2));
		expect(send).toHaveBeenLastCalledWith(
			sentFile(composer, "huge.zip", "application/zip"),
		);
		expect(upload).toHaveBeenCalledTimes(2);
	});

	it("uploads a refused file once and does not send it", async () => {
		upload.mockRejectedValue(refused);
		const { send } = renderComposer(composer);
		await attach(zip());
		await waitFor(() => expect(upload).toHaveBeenCalledOnce());
		await clickSend(composer);
		await waitFor(() => expect(send).toHaveBeenCalledOnce());
		expect(send.mock.calls[0][0]).toMatchObject(
			composer === "new chat"
				? { fileIDs: undefined }
				: { attachments: undefined },
		);
		expect(upload).toHaveBeenCalledOnce();
	});

	it("sends a stored image after a reload and never loads it", async () => {
		const load = vi.spyOn(globalThis, "fetch");
		const first = renderComposer(composer);
		await attach(image);
		await waitFor(() => expect(upload).toHaveBeenCalledOnce());
		await act(async () => {});
		if (composer === "new chat") {
			const draft = localStorage.getItem(persistedAttachmentsStorageKey);
			expect(JSON.parse(draft ?? "[]")).toMatchObject([
				{ fileId: "file-1", storedFileSize: 2048 },
			]);
		}
		first.unmount();
		resetChatDraftAttachmentRegistryForTest();

		const { send } = renderComposer(composer);
		await chip("big.png");
		await clickSend(composer);
		await waitFor(() => expect(send).toHaveBeenCalledOnce());
		expect(send).toHaveBeenLastCalledWith(
			sentFile(composer, "big.png", "image/png"),
		);
		expect(load).not.toHaveBeenCalled();
	});
});

it("refuses a file for the workspace while a send is pending", async () => {
	renderComposer("in chat", { workspace: MockWorkspace, sending: true });
	await attach(zip());
	expect(toast.error).toHaveBeenCalledWith(
		"Wait for the current message to finish sending, then add the file again.",
	);
	expect(upload).not.toHaveBeenCalled();
});

const mockStoredPart: TypesGen.ChatFilePart = {
	type: "file",
	file_id: "file-1",
	media_type: "application/zip",
	name: "bundle.zip",
	stored_file_size: 2048,
};

it("cancels the upload of an edit that ends", async () => {
	upload.mockReturnValue(
		createDeferred<TypesGen.UploadChatFileResponse>().promise,
	);
	renderComposer("in chat", { editing: [mockStoredPart] });
	await attach(createMockFile("new.zip", "application/zip"));
	await chip("new.zip");
	await userEvent.click(screen.getByRole("button", { name: /Cancel edit/ }));
	expect(upload.mock.calls[0][2]?.signal?.aborted).toBe(true);
});

it.each([
	[false, [{ fileId: "file-1", mediaType: "application/zip" }]],
	[true, undefined],
])("edits a message with a zip (experiment off: %s)", async (off, want) => {
	const editing = getEditableContentPayload([
		mockStoredPart,
	]).fileBlocks?.filter((block) => block.type === "file");
	const { send } = renderComposer("in chat", { off, editing });
	await screen.findByRole("button", { name: "Save edit" });
	await clickSend("in chat");
	await waitFor(() => expect(send).toHaveBeenCalledOnce());
	expect(send.mock.calls[0][0].attachments).toEqual(
		want?.map((attachment) => ({
			...attachment,
			name: "bundle.zip",
			storedFileSize: 2048,
		})),
	);
});

it("starts an upload again after a reload", async () => {
	upload.mockReturnValue(
		createDeferred<TypesGen.UploadChatFileResponse>().promise,
	);
	const saved = vi.spyOn(Storage.prototype, "setItem");
	const first = renderComposer("in chat");
	await attach(zip());
	await waitFor(() =>
		expect(saved).toHaveBeenCalledWith(
			expect.any(String),
			expect.stringContaining("bundle.zip"),
		),
	);
	first.unmount();
	resetChatDraftAttachmentRegistryForTest();

	renderComposer("in chat");
	await waitFor(() => expect(upload).toHaveBeenCalledTimes(2));
	expect(upload.mock.calls[1][2]?.signal?.aborted).toBe(false);
});

it("does not read a large file into the draft", async () => {
	upload.mockReturnValue(
		createDeferred<TypesGen.UploadChatFileResponse>().promise,
	);
	const read = vi.spyOn(FileReader.prototype, "readAsDataURL");
	renderComposer("in chat");
	await attach(createMockFile("huge.zip", "application/zip", 11 * mib));
	await waitFor(() => expect(upload).toHaveBeenCalledOnce());
	expect(read).not.toHaveBeenCalled();
});

it.each([
	[undefined, "File too large (13.0 MiB). Maximum is 10 MiB."],
	[{ maxBytes: mib }, "File too large (13.0 MiB). Maximum is 10 MiB."],
	[{ maxBytes: 12 * mib }, "File too large (13.0 MiB). Maximum is 12 MiB."],
])("names the limit of %o", (storedFiles, error) => {
	expect(
		formatAgentAttachmentTooLargeError(
			13 * mib,
			chatFileUploadLimit(storedFiles),
		),
	).toBe(error);
});

it.each([
	["a refusal", refused, {}, false],
	[
		"a busy server",
		mockAxiosError({ status: 503, message: "Busy." }),
		{},
		true,
	],
	["a lost connection", new Error("Network Error"), {}, true],
	["the experiment off", new Error("Network Error"), undefined, false],
])("decides on a retry after %s", (_, error, storedFiles, want) => {
	expect(canRetryUpload(error, storedFiles)).toBe(want);
});

describe("uploadForkChatFile", () => {
	const busy = (retryAfter: string) => {
		const error = mockAxiosError({ status: 503, message: "Busy." });
		if (error.response) {
			error.response.headers = { "retry-after": retryAfter };
		}
		return error;
	};
	const start = () => {
		const abort = new AbortController();
		const settled = vi.fn();
		void uploadForkChatFile(zip(), "org", abort.signal, vi.fn()).then(
			settled,
			settled,
		);
		return { abort, settled };
	};
	beforeEach(() => void vi.useFakeTimers());
	afterEach(() => void vi.useRealTimers());

	it("waits as long as a busy server asks, at most 30 seconds, three times", async () => {
		const last = busy("2");
		upload
			.mockRejectedValueOnce(busy("2"))
			.mockRejectedValueOnce(busy("600"))
			.mockRejectedValue(last);
		const { settled } = start();
		for (const [ms, calls] of [
			[1999, 1],
			[1, 2],
			[29_999, 2],
			[1, 3],
			[2000, 4],
			[60_000, 4],
		]) {
			await vi.advanceTimersByTimeAsync(ms);
			expect(upload).toHaveBeenCalledTimes(calls);
		}
		expect(settled).toHaveBeenCalledWith(last);
	});

	it("reports whole percents, each one once", async () => {
		const onProgress = vi.fn();
		upload.mockImplementation(async (_file, _organizationId, config) => {
			for (const loaded of [1000, 1001, 2000]) {
				config?.onUploadProgress?.({
					loaded,
					total: 3000,
					bytes: 1,
					lengthComputable: true,
				});
			}
			return mockStoredUpload;
		});
		await uploadForkChatFile(
			zip(),
			"org",
			new AbortController().signal,
			onProgress,
		);
		expect(onProgress.mock.calls).toEqual([[33], [66]]);
	});

	it("does not wait after a refusal", async () => {
		upload.mockRejectedValue(refused);
		const { settled } = start();
		await vi.advanceTimersByTimeAsync(0);
		expect(settled).toHaveBeenCalledWith(refused);
	});

	it("stops waiting when the file is removed", async () => {
		upload.mockRejectedValue(busy("2"));
		const { abort, settled } = start();
		await vi.advanceTimersByTimeAsync(1000);
		abort.abort();
		await vi.advanceTimersByTimeAsync(5000);
		expect(settled).toHaveBeenCalledOnce();
		expect(upload).toHaveBeenCalledOnce();
	});
});
