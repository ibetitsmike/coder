// This file is fork code: tests for the fork-staged-attachments composer hook.

import { act, renderHook, waitFor } from "@testing-library/react";
import { type QueryClient, QueryClientProvider } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as stagedApi from "#/api/forkStagedFiles";
import { forkChatStagedFilesKey } from "#/api/queries/forkStagedFiles";
import type {
	ChatMessagePart,
	Experiment,
	ForkChatStagedFile,
} from "#/api/typesGenerated";
import { toast } from "#/components/Toaster/toast";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { createDeferred } from "#/testHelpers/deferred";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import { MockForkChatStagedFile } from "#/testHelpers/forkStagedFiles";
import { createTestQueryClient } from "#/testHelpers/renderHelpers";
import {
	useForkEditStagedFiles,
	useForkStagedFiles,
} from "./useForkStagedFiles";

const chatId = "chat-1";

const stagedFile = (
	id: string,
	state: ForkChatStagedFile["state"] = "staged",
	uploadId?: string,
): ForkChatStagedFile => ({
	...MockForkChatStagedFile,
	id,
	chat_id: chatId,
	upload_id: uploadId,
	name: `${id}.zip`,
	state,
});

const dashboardWrapper =
	(queryClient: QueryClient, experiments: Experiment[]) =>
	({ children }: React.PropsWithChildren) => (
		<QueryClientProvider client={queryClient}>
			<DashboardContext.Provider
				value={{
					entitlements: MockEntitlements,
					experiments,
					appearance: MockAppearanceConfig,
					buildInfo: MockBuildInfo,
					organizations: [MockDefaultOrganization],
					showOrganizations: false,
					canViewOrganizationSettings: false,
				}}
			>
				{children}
			</DashboardContext.Provider>
		</QueryClientProvider>
	);

const renderStaged = ({
	experiments = ["fork-staged-attachments"],
	listed = [],
}: {
	experiments?: Experiment[];
	listed?: ForkChatStagedFile[];
} = {}) => {
	const list = vi
		.spyOn(stagedApi, "getForkChatStagedFiles")
		.mockResolvedValue(listed);
	const queryClient = createTestQueryClient();
	const hook = renderHook(() => useForkStagedFiles(chatId, true), {
		wrapper: dashboardWrapper(queryClient, experiments),
	});
	return { list, queryClient, ...hook };
};

const zip = (name: string) =>
	new File(["abc"], name, { type: "application/zip" });

afterEach(() => {
	vi.restoreAllMocks();
});

describe("useForkStagedFiles", () => {
	it("does nothing while the experiment is off", async () => {
		const upload = vi.spyOn(stagedApi, "uploadForkChatStagedFile");
		const { list, result } = renderStaged({ experiments: [] });

		act(() => result.current.stage([zip("a.zip")]));

		expect(result.current.isActive).toBe(false);
		expect(result.current.entries).toEqual([]);
		expect(list).not.toHaveBeenCalled();
		expect(upload).not.toHaveBeenCalled();
	});

	it("uploads files one at a time and reports progress", async () => {
		const uploads = [
			createDeferred<ForkChatStagedFile>(),
			createDeferred<ForkChatStagedFile>(),
		];
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockImplementation((_, __, options) => {
				options.onProgress?.(0.5);
				return uploads[upload.mock.calls.length - 1].promise;
			});
		const { list, result } = renderStaged();

		act(() => result.current.stage([zip("a.zip"), zip("b.zip")]));

		await waitFor(() => expect(upload).toHaveBeenCalledTimes(1));
		expect(result.current.isUploading).toBe(true);
		expect(result.current.entries).toMatchObject([
			{ name: "a.zip", status: "uploading", progress: 0.5 },
			{ name: "b.zip", status: "uploading", progress: 0 },
		]);

		list.mockResolvedValue([stagedFile("a")]);
		await act(async () => uploads[0].resolve(stagedFile("a")));
		await waitFor(() => expect(upload).toHaveBeenCalledTimes(2));
		list.mockResolvedValue([stagedFile("a"), stagedFile("b")]);
		await act(async () => uploads[1].resolve(stagedFile("b")));

		await waitFor(() => expect(result.current.isUploading).toBe(false));
		expect(result.current.sendableIds).toEqual(["a", "b"]);
	});

	it("keeps an uploaded file when an older list lands after the upload", async () => {
		const lists = [
			createDeferred<ForkChatStagedFile[]>(),
			createDeferred<ForkChatStagedFile[]>(),
		];
		vi.spyOn(stagedApi, "uploadForkChatStagedFile").mockResolvedValue(
			stagedFile("a"),
		);
		const { list, result } = renderStaged();
		list.mockImplementation(() => lists[list.mock.calls.length - 1].promise);

		act(() => result.current.stage([zip("a.zip")]));
		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));
		await waitFor(() => expect(list).toHaveBeenCalledTimes(2));

		// The first list was requested before the upload ended.
		await act(async () => lists[0].resolve([stagedFile("b")]));
		expect(result.current.sendableIds).toEqual(["a"]);

		await act(async () => lists[1].resolve([stagedFile("b"), stagedFile("a")]));
		await waitFor(() => expect(result.current.sendableIds).toEqual(["b", "a"]));
	});

	it("shows a failed upload on its chip and retries it", async () => {
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockRejectedValueOnce(new Error("File type is not allowed."))
			.mockResolvedValueOnce(stagedFile("a"));
		const { list, result } = renderStaged();

		act(() => result.current.stage([zip("a.zip")]));
		await waitFor(() =>
			expect(result.current.entries).toMatchObject([
				{ name: "a.zip", status: "error", error: "File type is not allowed." },
			]),
		);
		expect(result.current.sendableIds).toEqual([]);

		list.mockResolvedValue([stagedFile("a")]);
		act(() => result.current.retry(result.current.entries[0].id));

		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));
		expect(upload).toHaveBeenCalledTimes(2);
		const [first, second] = upload.mock.calls.map(([, , options]) => options);
		expect(second.uploadId).toBe(first.uploadId);
		expect(result.current.entries).toMatchObject([{ id: "a" }]);
	});

	it("shows one chip for an upload whose response was lost", async () => {
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockRejectedValue(new Error("Network Error"));
		const { list, result } = renderStaged();
		await waitFor(() => expect(list).toHaveBeenCalledTimes(1));
		list.mockImplementation(async () => [
			stagedFile("a", "staged", upload.mock.calls[0][2].uploadId),
		]);

		act(() => result.current.stage([zip("a.zip")]));

		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));
		expect(result.current.entries).toMatchObject([
			{ id: "a", status: "staged" },
		]);
		expect(result.current.entries).toHaveLength(1);

		// Removing the stored file cancels its upload, so a retry still on
		// its way cannot store it again, and the failed chip stays gone.
		const uploadId = upload.mock.calls[0][2].uploadId;
		const cancel = vi
			.spyOn(stagedApi, "cancelForkChatStagedFileUpload")
			.mockResolvedValue(undefined);
		const remove = vi.spyOn(stagedApi, "deleteForkChatStagedFile");
		list.mockResolvedValue([]);
		act(() => result.current.remove("a"));
		expect(result.current.entries).toEqual([]);
		await waitFor(() => expect(cancel).toHaveBeenCalledWith(chatId, uploadId));
		expect(remove).not.toHaveBeenCalled();
		await waitFor(() => expect(list).toHaveBeenCalledTimes(3));
		expect(result.current.entries).toEqual([]);
	});

	it("drops a removed file whose canceled retry still succeeds", async () => {
		const retried = createDeferred<ForkChatStagedFile>();
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockRejectedValueOnce(new Error("Network Error"))
			.mockImplementationOnce(() => retried.promise);
		const cancel = vi
			.spyOn(stagedApi, "cancelForkChatStagedFileUpload")
			.mockResolvedValue(undefined);
		const { list, result } = renderStaged();
		await waitFor(() => expect(list).toHaveBeenCalledTimes(1));
		const afterFailure = createDeferred<ForkChatStagedFile[]>();
		list.mockImplementation(() => afterFailure.promise);
		const expectNothingSendable = () => {
			expect(result.current.entries).toEqual([]);
			expect(result.current.sendableIds).toEqual([]);
		};

		// The server stored the file, but the response was lost, and the list
		// that would show the file is still on its way.
		act(() => result.current.stage([zip("a.zip")]));
		await waitFor(() =>
			expect(result.current.entries).toMatchObject([{ status: "error" }]),
		);
		await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
		const uploadId = upload.mock.calls[0][2].uploadId;

		act(() => result.current.retry(uploadId));
		await waitFor(() => expect(upload).toHaveBeenCalledTimes(2));
		expect(upload.mock.calls[1][2].uploadId).toBe(uploadId);

		await act(async () =>
			afterFailure.resolve([stagedFile("a", "staged", uploadId)]),
		);
		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));
		expect(result.current.entries).toMatchObject([{ id: "a" }]);

		list.mockResolvedValue([]);
		act(() => result.current.remove("a"));
		expectNothingSendable();
		await waitFor(() => expect(cancel).toHaveBeenCalledWith(chatId, uploadId));
		await waitFor(() => expect(list).toHaveBeenCalledTimes(3));
		await act(async () => {});
		expectNothingSendable();

		// The aborted retry still reports success while the next list runs.
		const afterRetry = createDeferred<ForkChatStagedFile[]>();
		list.mockImplementation(() => afterRetry.promise);
		await act(async () => retried.resolve(stagedFile("a", "staged", uploadId)));
		await waitFor(() => expect(list).toHaveBeenCalledTimes(4));
		expectNothingSendable();
		await act(async () => afterRetry.resolve([]));
		expectNothingSendable();
	});

	it("keeps a failed upload apart from another file of the same name", async () => {
		vi.spyOn(stagedApi, "uploadForkChatStagedFile").mockRejectedValue(
			new Error("Network Error"),
		);
		const { list, result } = renderStaged();
		await waitFor(() => expect(list).toHaveBeenCalledTimes(1));
		list.mockResolvedValue([stagedFile("a", "staged", "other-upload")]);

		act(() => result.current.stage([zip("a.zip")]));

		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));
		expect(result.current.entries).toMatchObject([
			{ id: "a", status: "staged" },
			{ name: "a.zip", status: "error" },
		]);
	});

	it("restores staged files after a reload and hides the rest", async () => {
		const { result } = renderStaged({
			listed: [
				stagedFile("a"),
				stagedFile("b", "pending"),
				stagedFile("c", "uploading"),
			],
		});

		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));
		expect(result.current.entries).toMatchObject([{ id: "a" }]);
	});

	it("cancels an upload in flight when its chip is removed", async () => {
		let options: { uploadId: string; signal?: AbortSignal } | undefined;
		vi.spyOn(stagedApi, "uploadForkChatStagedFile").mockImplementation(
			(_, __, uploadOptions) => {
				options = uploadOptions;
				return new Promise(() => {});
			},
		);
		const cancelUpload = createDeferred<undefined>();
		const cancel = vi
			.spyOn(stagedApi, "cancelForkChatStagedFileUpload")
			.mockImplementation(() => cancelUpload.promise);
		const remove = vi.spyOn(stagedApi, "deleteForkChatStagedFile");
		const { list, queryClient, result } = renderStaged();

		act(() => result.current.stage([zip("a.zip")]));
		await waitFor(() => expect(options).toBeDefined());
		const uploadId = options?.uploadId ?? "";
		act(() => result.current.remove(result.current.entries[0].id));

		expect(options?.signal?.aborted).toBe(true);
		expect(result.current.entries).toEqual([]);
		await waitFor(() => expect(cancel).toHaveBeenCalledWith(chatId, uploadId));
		expect(remove).not.toHaveBeenCalled();

		// The server stored the file before the cancel reached it. A list
		// in the meantime must not offer it for sending.
		list.mockResolvedValue([stagedFile("a", "staged", uploadId)]);
		act(() => {
			void queryClient.invalidateQueries({
				queryKey: forkChatStagedFilesKey(chatId),
			});
		});
		await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
		expect(result.current.sendableIds).toEqual([]);
		expect(result.current.entries).toEqual([]);

		const calls = list.mock.calls.length;
		list.mockResolvedValue([]);
		await act(async () => cancelUpload.resolve(undefined));
		await waitFor(() => expect(list.mock.calls.length).toBeGreaterThan(calls));
		expect(result.current.entries).toEqual([]);
	});

	it("shows a removed upload again when its cancel fails", async () => {
		let uploadId = "";
		vi.spyOn(stagedApi, "uploadForkChatStagedFile").mockImplementation(
			(_, __, options) => {
				uploadId = options.uploadId;
				return new Promise(() => {});
			},
		);
		vi.spyOn(stagedApi, "cancelForkChatStagedFileUpload").mockRejectedValue(
			new Error("Cancel failed"),
		);
		const toastError = vi.spyOn(toast, "error");
		const { list, result } = renderStaged();

		act(() => result.current.stage([zip("a.zip")]));
		await waitFor(() => expect(uploadId).not.toBe(""));
		list.mockResolvedValue([stagedFile("a", "staged", uploadId)]);
		act(() => result.current.remove(result.current.entries[0].id));

		await waitFor(() =>
			expect(result.current.entries).toMatchObject([
				{ id: "a", status: "staged" },
			]),
		);
		expect(toastError).toHaveBeenCalledTimes(1);
	});

	it("holds back overlapping removals and restores the one that fails", async () => {
		const deletes = {
			a: createDeferred<undefined>(),
			b: createDeferred<undefined>(),
		};
		const remove = vi
			.spyOn(stagedApi, "deleteForkChatStagedFile")
			.mockImplementation((_, id) =>
				id === "a" ? deletes.a.promise : deletes.b.promise,
			);
		const toastError = vi.spyOn(toast, "error");
		const { list, result } = renderStaged({
			listed: [stagedFile("a"), stagedFile("b")],
		});
		await waitFor(() => expect(result.current.sendableIds).toEqual(["a", "b"]));

		act(() => result.current.remove("a"));
		act(() => result.current.remove("b"));

		expect(result.current.sendableIds).toEqual([]);
		await waitFor(() => expect(remove).toHaveBeenCalledTimes(2));

		list.mockResolvedValue([stagedFile("a")]);
		await act(async () => deletes.b.resolve(undefined));
		await act(async () => deletes.a.reject(new Error("Delete failed")));

		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));
		expect(toastError).toHaveBeenCalledTimes(1);
	});

	it("holds back sent files until a list requested after the send", async () => {
		const { list, result } = renderStaged({
			listed: [stagedFile("a"), stagedFile("b")],
		});
		await waitFor(() => expect(result.current.sendableIds).toEqual(["a", "b"]));

		let sent: readonly string[] = [];
		act(() => {
			sent = result.current.beginSend();
		});
		expect(sent).toEqual(["a", "b"]);
		expect(result.current.sendableIds).toEqual([]);

		// The send fails for b only. The list after it shows b still staged.
		list.mockResolvedValue([stagedFile("a", "queued"), stagedFile("b")]);
		act(() => result.current.endSend(sent));

		await waitFor(() => expect(result.current.sendableIds).toEqual(["b"]));
	});

	it("holds back a file restored after a failed send while its upload is canceled", async () => {
		const canceled = createDeferred<undefined>();
		const cancel = vi
			.spyOn(stagedApi, "cancelForkChatStagedFileUpload")
			.mockImplementation(() => canceled.promise);
		const toastError = vi.spyOn(toast, "error");
		const { list, result } = renderStaged({
			listed: [stagedFile("a", "staged", "upload-a")],
		});
		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));

		let sent: readonly string[] = [];
		act(() => {
			sent = result.current.beginSend();
		});
		act(() => result.current.endSend(sent));
		await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));

		act(() => result.current.remove("a"));
		expect(result.current.entries).toEqual([]);
		expect(result.current.sendableIds).toEqual([]);
		await waitFor(() =>
			expect(cancel).toHaveBeenCalledWith(chatId, "upload-a"),
		);
		expect(result.current.entries).toEqual([]);
		expect(result.current.sendableIds).toEqual([]);

		await act(async () => canceled.reject(new Error("Cancel failed")));
		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));
		expect(toastError).toHaveBeenCalledTimes(1);
	});

	it("keeps a sent file held back while an older list lands", async () => {
		const poll = createDeferred<ForkChatStagedFile[]>();
		const { list, queryClient, result } = renderStaged({
			listed: [stagedFile("a")],
		});
		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));

		let sent: readonly string[] = [];
		act(() => {
			sent = result.current.beginSend();
		});
		// A poll requested during the send still sees the file as staged.
		list.mockImplementationOnce(() => poll.promise);
		act(() => {
			void queryClient.invalidateQueries({
				queryKey: forkChatStagedFilesKey(chatId),
			});
		});
		await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
		await act(async () => poll.resolve([stagedFile("a")]));
		expect(result.current.sendableIds).toEqual([]);

		list.mockResolvedValue([stagedFile("a", "queued")]);
		act(() => result.current.endSend(sent));
		await waitFor(() => expect(list).toHaveBeenCalledTimes(3));
		expect(result.current.sendableIds).toEqual([]);
		expect(result.current.entries).toEqual([]);
	});

	it("restores a failed send while the first list is still loading", async () => {
		const first = createDeferred<ForkChatStagedFile[]>();
		vi.spyOn(stagedApi, "uploadForkChatStagedFile").mockResolvedValue(
			stagedFile("a"),
		);
		vi.spyOn(stagedApi, "getForkChatStagedFiles").mockImplementationOnce(
			() => first.promise,
		);
		const { result } = renderStaged({ listed: [stagedFile("a")] });

		act(() => result.current.stage([zip("a.zip")]));
		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));

		let sent: readonly string[] = [];
		act(() => {
			sent = result.current.beginSend();
		});
		act(() => result.current.endSend(sent));

		// The first list predates the upload and the send, so it must not
		// stand in for the list that endSend requests.
		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));
		await act(async () => first.resolve([]));
		expect(result.current.sendableIds).toEqual(["a"]);
	});

	it("reports a list that fails to load and loads it again", async () => {
		vi.spyOn(stagedApi, "getForkChatStagedFiles").mockRejectedValueOnce(
			new Error("Service unavailable"),
		);
		const { list, result } = renderStaged();

		await waitFor(() =>
			expect(result.current.listError).toBe("Service unavailable"),
		);

		list.mockResolvedValue([stagedFile("a")]);
		act(() => result.current.reloadList());

		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));
		expect(result.current.listError).toBeUndefined();
	});
});

describe("useForkEditStagedFiles", () => {
	const blocks: readonly ChatMessagePart[] = [
		{ type: "file", media_type: "image/png", file_id: "inline-1" },
		{ type: "fork-staged-file", file_id: "staged-1", name: "a.zip" },
		{ type: "fork-staged-file", file_id: "staged-2" },
	];
	const renderEdit = (
		experiments: Experiment[] = ["fork-staged-attachments"],
		enabled = true,
	) =>
		renderHook(
			(props: { blocks: readonly ChatMessagePart[] }) =>
				useForkEditStagedFiles(props.blocks, enabled),
			{
				initialProps: { blocks },
				wrapper: dashboardWrapper(createTestQueryClient(), experiments),
			},
		);

	it("keeps the staged files of the edited message", () => {
		const { result } = renderEdit();

		expect(result.current.ids).toEqual(["staged-1", "staged-2"]);
		expect(result.current.props?.entries).toEqual([
			{ id: "staged-1", name: "a.zip", status: "staged" },
			{ id: "staged-2", name: "Staged file", status: "staged" },
		]);
	});

	it("drops a removed file until another edit starts", () => {
		const { result, rerender } = renderEdit();

		act(() => result.current.props?.onRemove("staged-1"));
		expect(result.current.ids).toEqual(["staged-2"]);
		expect(result.current.props?.entries.map((entry) => entry.id)).toEqual([
			"staged-2",
		]);

		rerender({ blocks: [...blocks] });
		expect(result.current.ids).toEqual(["staged-1", "staged-2"]);
	});

	it("keeps nothing while the experiment is off or no queued edit runs", () => {
		expect(renderEdit([]).result.current).toEqual({
			ids: [],
			props: undefined,
		});
		expect(renderEdit(undefined, false).result.current).toEqual({
			ids: [],
			props: undefined,
		});
	});
});
