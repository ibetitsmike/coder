// This file is fork code for the fork-staged-attachments experiment.

import {
	act,
	render,
	renderHook,
	screen,
	waitFor,
} from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { type QueryClient, QueryClientProvider } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as stagedApi from "#/api/forkStagedFiles";
import { forkChatStagedFilesKey } from "#/api/queries/forkStagedFiles";
import type {
	ChatMessage,
	Experiment,
	ForkChatStagedFile,
} from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { createDeferred } from "#/testHelpers/deferred";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
	mockAxiosError,
} from "#/testHelpers/entities";
import {
	MockForkChatStagedFile,
	MockForkChatStagedFileDelivered,
	MockForkChatStagedFileFailed,
	MockForkChatStagedFilePending,
	MockForkStagedFileMessage,
} from "#/testHelpers/forkStagedFiles";
import { createTestQueryClient } from "#/testHelpers/renderHelpers";
import { useForkStagedFiles } from "../../hooks/useForkStagedFiles";
import {
	ForkStagedMessageFiles,
	useForkStagedFileRetries,
	useForkStagedMessageFilesList,
} from "./ForkStagedMessageFiles";
import {
	getForkStagedMessageFiles,
	getForkStagedMessageFileViews,
} from "./forkStagedMessageFiles";
import { deriveMessageDisplayState } from "./messageHelpers";
import { parseMessageContent } from "./messageParsing";

const chatId = MockForkChatStagedFile.chat_id;
const fileId = MockForkChatStagedFile.id;
const name = MockForkChatStagedFile.name;
const deliveredPath = MockForkChatStagedFileDelivered.delivered_path ?? "";

const parts = getForkStagedMessageFiles(MockForkStagedFileMessage)?.parts ?? [];

const filesById = (file: ForkChatStagedFile) => new Map([[file.id, file]]);

const wrapper =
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

afterEach(() => {
	vi.useRealTimers();
	vi.restoreAllMocks();
});

describe("getForkStagedMessageFiles", () => {
	it("returns the staged file parts of a user message", () => {
		const message: ChatMessage = {
			...MockForkStagedFileMessage,
			content: [
				...(MockForkStagedFileMessage.content ?? []),
				{ type: "fork-staged-file", name: "no-id.zip" },
			],
		};
		expect(getForkStagedMessageFiles(message)).toEqual({
			chatId,
			parts: [{ type: "fork-staged-file", name, file_id: fileId }],
		});
	});

	it("returns undefined for a message without staged files", () => {
		expect(
			getForkStagedMessageFiles({
				...MockForkStagedFileMessage,
				content: [{ type: "text", text: "Hello" }],
			}),
		).toBeUndefined();
	});

	it("returns undefined for an assistant message", () => {
		expect(
			getForkStagedMessageFiles({
				...MockForkStagedFileMessage,
				role: "assistant",
			}),
		).toBeUndefined();
	});

	it("gives the display state of a user message its staged files", () => {
		const state = deriveMessageDisplayState({
			message: MockForkStagedFileMessage,
			parsed: parseMessageContent(MockForkStagedFileMessage.content),
			hideActions: false,
			hasActiveStream: false,
			isAwaitingFirstStreamChunk: false,
		});
		expect(state.forkStagedFiles).toEqual({ chatId, parts });
	});
});

describe("getForkStagedMessageFileViews", () => {
	it("gives a delivered file its workspace path", () => {
		expect(
			getForkStagedMessageFileViews(
				parts,
				filesById(MockForkChatStagedFileDelivered),
				"loaded",
			),
		).toEqual([
			{
				kind: "delivered",
				id: fileId,
				name,
				path: deliveredPath,
				size: MockForkChatStagedFile.size_bytes,
			},
		]);
	});

	it.each([
		[
			"a waiting file",
			filesById(MockForkChatStagedFilePending),
			"loaded",
			"Waiting for a workspace",
			"waiting",
		],
		[
			"a file being copied, even with a path",
			filesById({ ...MockForkChatStagedFileDelivered, state: "delivering" }),
			"loaded",
			"Copying to the workspace",
			"busy",
		],
		[
			"a failed file",
			filesById(MockForkChatStagedFileFailed),
			"loaded",
			MockForkChatStagedFileFailed.error,
			"error",
		],
		[
			"a failed file without an error",
			filesById({ ...MockForkChatStagedFileFailed, error: undefined }),
			"loaded",
			"Copying to the workspace failed",
			"error",
		],
		[
			"a delivered file without a path",
			filesById({ ...MockForkChatStagedFileDelivered, delivered_path: "" }),
			"loaded",
			"Waiting for a workspace",
			"waiting",
		],
		["a list that loads", undefined, "loading", "Checking status", "busy"],
		["a list that failed", undefined, "error", "Status unavailable", "waiting"],
		["a file that is gone", new Map(), "loaded", "No longer staged", "gone"],
	] as const)(
		"gives %s a status and no path",
		(_, files, listState, status, tone) => {
			expect(getForkStagedMessageFileViews(parts, files, listState)).toEqual([
				{
					kind: "status",
					id: fileId,
					name,
					status,
					tone,
					canRetry: tone === "error",
				},
			]);
		},
	);

	it.each([
		[
			"a failed file with a retry in flight",
			MockForkChatStagedFileFailed,
			{ status: "pending" },
			{ status: "Retrying", tone: "busy", canRetry: false },
		],
		[
			"a failed file whose retry was refused",
			MockForkChatStagedFileFailed,
			{ status: "error", error: "The staged attachment expired." },
			{
				status: "The staged attachment expired.",
				tone: "error",
				canRetry: true,
			},
		],
		[
			"a file that waits again after a refused retry",
			MockForkChatStagedFilePending,
			{ status: "error", error: "The staged attachment expired." },
			{ status: "Waiting for a workspace", tone: "waiting", canRetry: false },
		],
	] as const)("gives %s its retry status", (_, file, retry, status) => {
		expect(
			getForkStagedMessageFileViews(
				parts,
				filesById(file),
				"loaded",
				new Map([[fileId, retry]]),
			),
		).toEqual([{ kind: "status", id: fileId, name, ...status }]);
	});

	it("names a part without a name after its file", () => {
		const [view] = getForkStagedMessageFileViews(
			[{ type: "fork-staged-file", file_id: fileId }],
			filesById(MockForkChatStagedFilePending),
			"loaded",
		);
		expect(view.name).toBe(name);
	});
});

describe("useForkStagedMessageFilesList", () => {
	it("reads no cached list and fetches nothing with the experiment off", async () => {
		const list = vi
			.spyOn(stagedApi, "getForkChatStagedFiles")
			.mockResolvedValue([MockForkChatStagedFileDelivered]);
		const queryClient = createTestQueryClient();
		queryClient.setQueryData(forkChatStagedFilesKey(chatId), {
			files: [MockForkChatStagedFileDelivered],
			requestSeq: 0,
		});
		const { result } = renderHook(() => useForkStagedMessageFilesList(chatId), {
			wrapper: wrapper(queryClient, []),
		});
		expect(result.current).toEqual({ files: undefined, listState: "error" });
		expect(
			getForkStagedMessageFileViews(
				parts,
				result.current.files,
				result.current.listState,
			),
		).toEqual([
			{
				kind: "status",
				id: fileId,
				name,
				status: "Status unavailable",
				tone: "waiting",
				canRetry: false,
			},
		]);
		await act(() => Promise.resolve());
		expect(list).not.toHaveBeenCalled();
	});

	it("reads the chat's staged files by ID", async () => {
		const list = vi
			.spyOn(stagedApi, "getForkChatStagedFiles")
			.mockResolvedValue([MockForkChatStagedFileFailed]);
		const { result } = renderHook(() => useForkStagedMessageFilesList(chatId), {
			wrapper: wrapper(createTestQueryClient(), ["fork-staged-attachments"]),
		});
		expect(result.current.listState).toBe("loading");
		await waitFor(() => expect(result.current.listState).toBe("loaded"));
		expect(result.current.files).toEqual(
			filesById(MockForkChatStagedFileFailed),
		);
		expect(list).toHaveBeenCalledWith(chatId, expect.anything());
	});

	it("reports a list that failed to load", async () => {
		vi.spyOn(stagedApi, "getForkChatStagedFiles").mockRejectedValue(
			new Error("unavailable"),
		);
		const { result } = renderHook(() => useForkStagedMessageFilesList(chatId), {
			wrapper: wrapper(createTestQueryClient(), ["fork-staged-attachments"]),
		});
		await waitFor(() => expect(result.current.listState).toBe("error"));
		expect(result.current.files).toBeUndefined();
	});
});

const useBubbleViews = () => {
	const { files, listState } = useForkStagedMessageFilesList(chatId);
	const { retries, retry } = useForkStagedFileRetries(chatId);
	return {
		view: getForkStagedMessageFileViews(parts, files, listState, retries)[0],
		retry,
	};
};

describe("retrying a failed staged file", () => {
	const renderBubble = async () => {
		const rendered = renderHook(useBubbleViews, {
			wrapper: wrapper(createTestQueryClient(), ["fork-staged-attachments"]),
		});
		await waitFor(() =>
			expect(rendered.result.current.view).toMatchObject({ tone: "error" }),
		);
		return rendered;
	};

	it("shows the retry until the list shows the file waiting again", async () => {
		const list = vi
			.spyOn(stagedApi, "getForkChatStagedFiles")
			.mockResolvedValueOnce([MockForkChatStagedFileFailed])
			.mockResolvedValue([MockForkChatStagedFilePending]);
		const retried = createDeferred<ForkChatStagedFile>();
		const retry = vi
			.spyOn(stagedApi, "retryForkChatStagedFile")
			.mockReturnValue(retried.promise);
		const { result } = await renderBubble();

		let done: Promise<void> = Promise.resolve();
		act(() => {
			done = result.current.retry(fileId);
		});
		expect(result.current.view).toMatchObject({
			status: "Retrying",
			canRetry: false,
		});
		await act(async () => {
			retried.resolve(MockForkChatStagedFilePending);
			await done;
		});

		expect(retry).toHaveBeenCalledWith(chatId, fileId);
		expect(list).toHaveBeenCalledTimes(2);
		expect(result.current.view).toMatchObject({
			status: "Waiting for a workspace",
			canRetry: false,
		});
	});

	it("shows the retried file waiting when the list then fails to load", async () => {
		const list = vi
			.spyOn(stagedApi, "getForkChatStagedFiles")
			.mockResolvedValueOnce([MockForkChatStagedFileFailed])
			.mockRejectedValue(mockAxiosError({ status: 500, message: "down" }));
		vi.spyOn(stagedApi, "retryForkChatStagedFile").mockResolvedValue(
			MockForkChatStagedFilePending,
		);
		const { result } = await renderBubble();

		await act(() => result.current.retry(fileId));

		expect(list).toHaveBeenCalledTimes(2);
		expect(result.current.view).toMatchObject({
			status: "Waiting for a workspace",
			canRetry: false,
		});
	});

	it("shows the error of a refused retry and allows another", async () => {
		const message = "The staged attachment expired. Upload the file again.";
		const list = vi
			.spyOn(stagedApi, "getForkChatStagedFiles")
			.mockResolvedValue([MockForkChatStagedFileFailed]);
		vi.spyOn(stagedApi, "retryForkChatStagedFile").mockRejectedValue(
			mockAxiosError({ status: 409, message }),
		);
		const { result } = await renderBubble();

		await act(() => result.current.retry(fileId));

		expect(list).toHaveBeenCalledTimes(2);
		expect(result.current.view).toMatchObject({
			status: message,
			tone: "error",
			canRetry: true,
		});
	});

	it("sends the retry when the chip's retry button is clicked", async () => {
		vi.spyOn(stagedApi, "getForkChatStagedFiles").mockResolvedValue([
			MockForkChatStagedFileFailed,
		]);
		const retry = vi
			.spyOn(stagedApi, "retryForkChatStagedFile")
			.mockResolvedValue(MockForkChatStagedFilePending);
		render(<ForkStagedMessageFiles chatId={chatId} parts={parts} />, {
			wrapper: wrapper(createTestQueryClient(), ["fork-staged-attachments"]),
		});

		await userEvent.click(
			await screen.findByRole("button", { name: `Retry copying ${name}` }),
		);

		await waitFor(() => expect(retry).toHaveBeenCalledWith(chatId, fileId));
	});
});

const ComposerReader: React.FC<{ editing: boolean }> = ({ editing }) => {
	useForkStagedFiles(chatId, !editing);
	return null;
};

const MessageBubble: React.FC = () => {
	useForkStagedMessageFilesList(chatId);
	return null;
};

const ListReaders: React.FC<{ editing: boolean; bubbles: number }> = ({
	editing,
	bubbles,
}) => (
	<>
		<ComposerReader editing={editing} />
		{Array.from({ length: bubbles }, (_, i) => (
			<MessageBubble key={i} />
		))}
	</>
);

describe("staged files list polling", () => {
	const advance = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

	// Mounts the composer, then three bubbles 3 seconds apart, so that a
	// timer of each bubble would fire apart from the composer's. Returns once
	// the composer's first poll is due.
	const renderReaders = async (editing: boolean) => {
		vi.useFakeTimers();
		const list = vi
			.spyOn(stagedApi, "getForkChatStagedFiles")
			.mockResolvedValue([MockForkChatStagedFilePending]);
		const { rerender } = render(<ListReaders editing={editing} bubbles={0} />, {
			wrapper: wrapper(createTestQueryClient(), ["fork-staged-attachments"]),
		});
		await advance(0);
		expect(list).toHaveBeenCalledTimes(1);
		for (let bubbles = 1; bubbles <= 3; bubbles++) {
			await advance(3_000);
			rerender(<ListReaders editing={editing} bubbles={bubbles} />);
		}
		await advance(1_000);
		return list;
	};

	it("polls once per interval however many bubbles read the list", async () => {
		const list = await renderReaders(false);
		expect(list).toHaveBeenCalledTimes(2);
		await advance(20_000);
		expect(list).toHaveBeenCalledTimes(4);
	});

	it("keeps polling while the composer edits a message", async () => {
		const list = await renderReaders(true);
		expect(list).toHaveBeenCalledTimes(2);
		await advance(10_000);
		expect(list).toHaveBeenCalledTimes(3);
	});
});
