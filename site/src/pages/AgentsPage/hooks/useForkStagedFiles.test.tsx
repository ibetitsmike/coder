// This file is fork code: tests for the fork-staged-attachments composer hook.

import { act, renderHook, waitFor } from "@testing-library/react";
import { QueryClientProvider } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as stagedApi from "#/api/forkStagedFiles";
import type { Experiment, ForkChatStagedFile } from "#/api/typesGenerated";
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
	return { list, ...hook };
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
		const resolvers: Array<(file: ForkChatStagedFile) => void> = [];
		const upload = vi
			.spyOn(stagedApi, "uploadForkChatStagedFile")
			.mockImplementation(
				(_, __, options) =>
					new Promise((resolve) => {
						options.onProgress?.(0.5);
						resolvers.push(resolve);
					}),
			);
		const { result } = renderStaged();

		act(() => result.current.stage([zip("a.zip"), zip("b.zip")]));

		await waitFor(() => expect(upload).toHaveBeenCalledTimes(1));
		expect(result.current.isUploading).toBe(true);
		expect(result.current.entries).toMatchObject([
			{ name: "a.zip", status: "uploading", progress: 0.5 },
			{ name: "b.zip", status: "uploading", progress: 0 },
		]);

		await act(async () => resolvers[0](stagedFile("a")));
		await waitFor(() => expect(upload).toHaveBeenCalledTimes(2));
		await act(async () => resolvers[1](stagedFile("b")));

		await waitFor(() => expect(result.current.isUploading).toBe(false));
		expect(result.current.sendableIds).toEqual(["a", "b"]);
		expect(result.current.entries).toMatchObject([
			{ id: "a", status: "staged" },
			{ id: "b", status: "staged" },
		]);
	});

	it("shows a failed upload on its chip", async () => {
		vi.spyOn(stagedApi, "uploadForkChatStagedFile").mockRejectedValue(
			new Error("File type is not allowed."),
		);
		const { result } = renderStaged();

		act(() => result.current.stage([zip("a.zip")]));

		await waitFor(() =>
			expect(result.current.entries).toMatchObject([
				{ name: "a.zip", status: "error", error: "File type is not allowed." },
			]),
		);
		expect(result.current.sendableIds).toEqual([]);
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

	it("deletes a staged file on the server", async () => {
		const remove = vi
			.spyOn(stagedApi, "deleteForkChatStagedFile")
			.mockResolvedValue();
		const { list, result } = renderStaged({ listed: [stagedFile("a")] });
		await waitFor(() => expect(result.current.sendableIds).toEqual(["a"]));
		list.mockResolvedValue([]);

		act(() => result.current.remove("a"));

		await waitFor(() => expect(result.current.entries).toEqual([]));
		expect(remove).toHaveBeenCalledWith(chatId, "a");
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

	it("hides the chips of files a message sends", async () => {
		const { result } = renderStaged({
			listed: [stagedFile("a"), stagedFile("b")],
		});
		await waitFor(() => expect(result.current.sendableIds).toEqual(["a", "b"]));

		act(() => result.current.markSent(["a"]));

		await waitFor(() => expect(result.current.sendableIds).toEqual(["b"]));
	});
});
