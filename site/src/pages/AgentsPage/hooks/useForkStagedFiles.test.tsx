// This file is fork code: tests for the fork-staged-attachments composer hook.

import { act, renderHook, waitFor } from "@testing-library/react";
import { QueryClientProvider } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as stagedApi from "#/api/forkStagedFiles";
import { forkChatStagedFilesKey } from "#/api/queries/forkStagedFiles";
import type { Experiment, ForkChatStagedFile } from "#/api/typesGenerated";
import { toast } from "#/components/Toaster/toast";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import { createTestQueryClient } from "#/testHelpers/renderHelpers";
import { useForkStagedFiles } from "./useForkStagedFiles";

const chatId = "chat-1";

const stagedFile = (
	id: string,
	state: ForkChatStagedFile["state"] = "staged",
): ForkChatStagedFile => ({
	id,
	chat_id: chatId,
	name: `${id}.zip`,
	media_type: "application/zip",
	size_bytes: 3,
	received_bytes: 3,
	state,
	created_at: "2026-01-01T00:00:00Z",
	expires_at: "2026-01-02T00:00:00Z",
});

const deferred = <T,>() => {
	let resolve: (value: T) => void = () => {};
	let reject: (error: unknown) => void = () => {};
	const promise = new Promise<T>((res, rej) => {
		resolve = res;
		reject = rej;
	});
	return { promise, resolve, reject };
};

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
		wrapper: ({ children }: React.PropsWithChildren) => (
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
		),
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
			deferred<ForkChatStagedFile>(),
			deferred<ForkChatStagedFile>(),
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
			deferred<ForkChatStagedFile[]>(),
			deferred<ForkChatStagedFile[]>(),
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
		expect(result.current.entries).toMatchObject([{ id: "a" }]);
	});

	it("shows a file stored by an upload whose response was lost", async () => {
		vi.spyOn(stagedApi, "uploadForkChatStagedFile").mockRejectedValue(
			new Error("Network Error"),
		);
		const { list, result } = renderStaged();
		await waitFor(() => expect(list).toHaveBeenCalledTimes(1));
		list.mockResolvedValue([stagedFile("a")]);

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

	it("aborts an upload in flight when its chip is removed", async () => {
		let signal: AbortSignal | undefined;
		vi.spyOn(stagedApi, "uploadForkChatStagedFile").mockImplementation(
			(_, __, options) => {
				signal = options.signal;
				return new Promise(() => {});
			},
		);
		const remove = vi.spyOn(stagedApi, "deleteForkChatStagedFile");
		const { result } = renderStaged();

		act(() => result.current.stage([zip("a.zip")]));
		await waitFor(() => expect(signal).toBeDefined());
		act(() => result.current.remove(result.current.entries[0].id));

		expect(signal?.aborted).toBe(true);
		expect(result.current.entries).toEqual([]);
		expect(remove).not.toHaveBeenCalled();
	});

	it("holds back overlapping removals and restores the one that fails", async () => {
		const deletes = {
			a: deferred<undefined>(),
			b: deferred<undefined>(),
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

	it("keeps a sent file held back while an older list lands", async () => {
		const poll = deferred<ForkChatStagedFile[]>();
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
		const first = deferred<ForkChatStagedFile[]>();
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
