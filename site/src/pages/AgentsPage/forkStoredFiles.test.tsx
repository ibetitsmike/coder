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
import { buildPendingContent } from "./components/ChatConversation/pendingContent";
import {
	ChatPageInput,
	type PendingAttachment,
} from "./components/ChatPageContent";
import { resetChatDraftAttachmentRegistryForTest } from "./hooks/useChatDraftAttachments";
import { canRetryUpload, uploadForkChatFile } from "./utils/forkStoredFiles";

// jsdom cannot decode an image.
vi.mock("./utils/resizeImage", () => ({
	resizeImageToMaxBytes: () => Promise.resolve(null),
}));

const mib = 1024 * 1024;
const zip = () => createMockFile("bundle.zip", "application/zip", 2048);
const largeLog = () =>
	createMockFile("server.log", "text/plain", MaxChatFileSizeBytes + 1);
const stored = { id: "file-1", stored_file_size: 2048 };
const chat = {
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
				chat={{ ...chat, workspace_id: workspace?.id }}
				workspace={workspace}
				workspaceAgent={workspace && MockWorkspaceAgent}
				store={store}
				modelCatalog={undefined}
				onSend={send}
				onDeleteQueuedMessage={vi.fn()}
				onPromoteQueuedMessage={vi.fn()}
				onInterrupt={vi.fn()}
				isInputDisabled={false}
				isSendPending={options.sending ?? false}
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

const uploadError = async () => {
	await userEvent.hover(
		await screen.findByRole("img", { name: "Upload error" }),
	);
	return (await screen.findByRole("tooltip")).textContent;
};

const clickSend = async (composer: Composer) => {
	if (composer === "new chat") {
		await userEvent.click(
			screen.getByRole("textbox", { name: "Chat message" }),
		);
		await userEvent.paste("look at this");
	}
	const button = screen.getByRole("button", { name: /^(Send|Save edit)$/ });
	await waitFor(() => expect(button).toBeEnabled());
	await userEvent.click(button);
};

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
		.mockResolvedValue(stored);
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
		expect(await uploadError()).toContain(
			"File too large (10.0 MiB). Maximum is 10 MiB.",
		);
		expect(upload).not.toHaveBeenCalled();

		const text = createMockFile("small.txt", "text/plain");
		await attach(text);
		await chip("small.txt");
		expect(upload.mock.calls).toEqual([[text, MockDefaultOrganization.id]]);
		expect(setting).not.toHaveBeenCalled();
	});

	const image = createMockFile("big.png", "image/png", 11 * mib);
	const small = createMockFile("small.txt", "text/plain");
	it.each([
		["a zip", zip(), undefined, "chat"],
		["a large log", largeLog(), undefined, "chat"],
		["a zip with a workspace", zip(), MockWorkspace, "workspace"],
		["a large log with a workspace", largeLog(), MockWorkspace, "workspace"],
		["a readable file", small, MockWorkspace, "chat"],
		["a large image", image, MockWorkspace, "chat"],
	])("sends %s to the right place", async (_, file, workspace, target) => {
		renderComposer(composer, { workspace });
		await attach(file);
		await chip(file.name);
		if (target === "chat") {
			await waitFor(() => expect(upload).toHaveBeenCalledOnce());
			expect(workspaceUpload).not.toHaveBeenCalled();
		} else {
			// A new chat uploads to its workspace after it is created.
			expect(workspaceUpload).toHaveBeenCalledTimes(
				composer === "in chat" ? 1 : 0,
			);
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
		expect(await uploadError()).toContain(
			"File too large (13.0 MiB). Maximum is 12 MiB.",
		);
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

	it("shows the progress, holds the send, and cancels on remove", async () => {
		upload.mockReturnValue(createDeferred<typeof stored>().promise);
		const { send } = renderComposer(composer);
		await attach(zip());
		await chip("bundle.zip");
		const config = upload.mock.calls[0][2];
		act(() =>
			config?.onUploadProgress?.({
				loaded: 1,
				total: 3,
				bytes: 1,
				lengthComputable: true,
			}),
		);
		expect(
			screen.getByRole("progressbar", { name: "Uploading bundle.zip" }),
		).toHaveTextContent("33%");
		expect(screen.getByRole("button", { name: "Send" })).toBeDisabled();
		expect(send).not.toHaveBeenCalled();

		await userEvent.click(await chip("bundle.zip"));
		expect(config?.signal?.aborted).toBe(true);
		expect(screen.queryByRole("progressbar")).toBeNull();
	});

	it("shows the limit of the server and offers no retry", async () => {
		upload.mockRejectedValue(
			mockAxiosError({
				status: 413,
				message: "File too large.",
				detail: "Maximum file size is 1024 bytes.",
			}),
		);
		renderComposer(composer);
		await attach(zip());
		expect(await uploadError()).toContain("Maximum file size is 1024 bytes.");
		expect(screen.queryByRole("button", { name: /Retry upload/ })).toBeNull();
		expect(upload).toHaveBeenCalledOnce();
	});

	it("retries, keeps the file over a reload and a failed send, and says what happens to it", async () => {
		upload.mockRejectedValueOnce(new Error("Network Error"));
		const first = renderComposer(composer);
		const file = createMockFile("huge.zip", "application/zip", 11 * mib);
		await attach(file);
		await userEvent.click(
			await screen.findByRole("button", { name: "Retry upload of huge.zip" }),
		);
		const line =
			"huge.zip: the agent saves it into the workspace when it needs it.";
		await screen.findByText(line);
		expect(screen.queryByText(/could not be saved as a draft/)).toBeNull();
		first.unmount();
		resetChatDraftAttachmentRegistryForTest();

		const { send } = renderComposer(composer);
		await screen.findByText(line);
		send.mockRejectedValueOnce(new Error("The experiment is off."));
		await clickSend(composer);
		await waitFor(() => expect(send).toHaveBeenCalledOnce());
		await screen.findByText(line);
		await clickSend(composer);
		await waitFor(() => expect(send).toHaveBeenCalledTimes(2));
		expect(send).toHaveBeenLastCalledWith(
			expect.objectContaining(
				composer === "new chat"
					? { fileIDs: ["file-1"] }
					: {
							attachments: [
								{
									fileId: "file-1",
									mediaType: "application/zip",
									name: "huge.zip",
									storedFileSize: 2048,
								},
							],
						},
			),
		);
		expect(upload).toHaveBeenCalledTimes(2);
	});
});

it("warns while the draft of a large file is only in memory", async () => {
	const pending = createDeferred<typeof stored>();
	upload.mockReturnValue(pending.promise);
	renderComposer("in chat");
	await attach(createMockFile("huge.zip", "application/zip", 11 * mib));
	await screen.findByText(/could not be saved as a draft/);
	await act(async () => pending.resolve(stored));
	expect(screen.queryByText(/could not be saved as a draft/)).toBeNull();
});

it("shows a stored image as a file", async () => {
	upload.mockResolvedValue({ id: "file-1", stored_file_size: 11 * mib });
	renderComposer("in chat");
	await attach(createMockFile("big.png", "image/png", 11 * mib));
	await screen.findByText(/^big.png: the agent saves it/);
	expect(screen.queryByRole("img", { name: "big.png" })).toBeNull();
});

it("refuses a file for the workspace while a send is pending", async () => {
	renderComposer("in chat", { workspace: MockWorkspace, sending: true });
	await attach(zip());
	expect(toast.error).toHaveBeenCalledWith(
		"Wait for the current message to finish sending, then add the file again.",
	);
	expect(upload).not.toHaveBeenCalled();
});

const storedPart: TypesGen.ChatFilePart = {
	type: "file",
	file_id: "file-1",
	media_type: "application/zip",
	name: "bundle.zip",
	stored_file_size: 2048,
};

it("cancels the upload of an edit that ends", async () => {
	upload.mockReturnValue(createDeferred<typeof stored>().promise);
	renderComposer("in chat", { editing: [storedPart] });
	await attach(createMockFile("new.zip", "application/zip"));
	await chip("new.zip");
	await userEvent.click(screen.getByRole("button", { name: /Cancel edit/ }));
	expect(upload.mock.calls[0][2]?.signal?.aborted).toBe(true);
});

it.each([
	[false, [{ fileId: "file-1", mediaType: "application/zip" }]],
	[true, undefined],
])("edits a message with a zip (experiment off: %s)", async (off, want) => {
	const editing = getEditableContentPayload([storedPart]).fileBlocks?.filter(
		(block) => block.type === "file",
	);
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

it("gives the message being sent the size of a stored file", () => {
	const attachment = { fileId: "file-1", mediaType: "application/zip" };
	const content = (attachments: PendingAttachment[]) =>
		buildPendingContent({
			requestContent: [{ type: "file", file_id: "file-1" }],
			attachmentMediaTypes: new Map([["file-1", "application/zip"]]),
			attachments,
		});
	const part = {
		type: "file",
		file_id: "file-1",
		media_type: "application/zip",
	};
	expect(content([attachment])).toEqual([part]);
	expect(
		content([{ ...attachment, name: "bundle.zip", storedFileSize: 2048 }]),
	).toEqual([{ ...part, name: "bundle.zip", stored_file_size: 2048 }]);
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
		expect(canRetryUpload(last, {})).toBe(true);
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
