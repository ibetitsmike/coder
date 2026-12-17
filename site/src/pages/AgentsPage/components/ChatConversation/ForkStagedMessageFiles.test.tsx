// This file is fork code for the fork-staged-attachments experiment.

import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClientProvider } from "react-query";
import { defaultUrlTransform } from "streamdown";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as stagedApi from "#/api/forkStagedFiles";
import type {
	ChatMessage,
	Experiment,
	ForkChatStagedFile,
} from "#/api/typesGenerated";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import {
	MockAppearanceConfig,
	MockBuildInfo,
	MockDefaultOrganization,
	MockEntitlements,
} from "#/testHelpers/entities";
import {
	MockForkChatStagedFile,
	MockForkChatStagedFileDelivered,
	MockForkChatStagedFileFailed,
	MockForkChatStagedFilePending,
	MockForkStagedFileMessage,
} from "#/testHelpers/forkStagedFiles";
import {
	createTestQueryClient,
	renderComponent,
} from "#/testHelpers/renderHelpers";
import {
	ForkStagedMessageFileChips,
	ForkStagedMessageFiles,
} from "./ForkStagedMessageFiles";
import { getForkStagedMessageFiles } from "./forkStagedMessageFiles";
import { deriveMessageDisplayState } from "./messageHelpers";
import { parseMessageContent } from "./messageParsing";
import { UserMessageContent } from "./UserMessageContent";

const deliveredPath = MockForkChatStagedFileDelivered.delivered_path ?? "";

const parts = getForkStagedMessageFiles(MockForkStagedFileMessage)?.parts ?? [];

const renderChips = (
	files: ReadonlyMap<string, ForkChatStagedFile> | undefined,
	listFailed?: boolean,
) =>
	renderComponent(
		<ForkStagedMessageFileChips
			parts={parts}
			files={files}
			listFailed={listFailed}
		/>,
	);

const filesById = (file: ForkChatStagedFile) => new Map([[file.id, file]]);

afterEach(() => {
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
			chatId: MockForkChatStagedFile.chat_id,
			parts: [
				{
					type: "fork-staged-file",
					name: MockForkChatStagedFile.name,
					file_id: MockForkChatStagedFile.id,
				},
			],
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
});

describe("ForkStagedMessageFileChips", () => {
	it.each([
		[
			"a waiting file",
			filesById(MockForkChatStagedFilePending),
			false,
			"Waiting for a workspace",
		],
		[
			"a file being copied",
			filesById({ ...MockForkChatStagedFile, state: "delivering" }),
			false,
			"Copying to the workspace",
		],
		[
			"a failed file",
			filesById(MockForkChatStagedFileFailed),
			false,
			MockForkChatStagedFileFailed.error ?? "",
		],
		["a list that loads", undefined, false, "Checking status"],
		["a list that failed", undefined, true, "Status unavailable"],
		["a file that is gone", new Map(), false, "No longer staged"],
	])(
		"shows the status of %s without a workspace path",
		async (_, files, listFailed, status) => {
			const user = userEvent.setup();
			renderChips(files, listFailed);
			expect(screen.getByText(status).textContent).toBe(status);
			expect(screen.queryByRole("button")).toBeNull();
			await user.hover(screen.getByText(MockForkChatStagedFile.name));
			expect(screen.queryByText(deliveredPath)).toBeNull();
		},
	);

	it("shows the workspace path of a delivered file", async () => {
		const user = userEvent.setup();
		renderChips(filesById(MockForkChatStagedFileDelivered));
		expect(screen.queryByText("Waiting for a workspace")).toBeNull();
		await user.hover(
			screen.getByRole("button", {
				name: new RegExp(MockForkChatStagedFile.name),
			}),
		);
		await waitFor(() =>
			expect(screen.getAllByText(deliveredPath).length).toBeGreaterThan(0),
		);
	});

	it("does not show a path that a file has before it is delivered", () => {
		renderChips(
			filesById({ ...MockForkChatStagedFileDelivered, state: "delivering" }),
		);
		expect(screen.getByText("Copying to the workspace").textContent).toBe(
			"Copying to the workspace",
		);
		expect(screen.queryByRole("button")).toBeNull();
	});
});

const parsedMessage = parseMessageContent(MockForkStagedFileMessage.content);

const renderContainer = (
	experiments: Experiment[],
	children: React.ReactNode = (
		<ForkStagedMessageFiles
			chatId={MockForkChatStagedFile.chat_id}
			parts={parts}
		/>
	),
) =>
	renderComponent(
		<QueryClientProvider client={createTestQueryClient()}>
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
		</QueryClientProvider>,
	);

describe("ForkStagedMessageFiles", () => {
	it("shows the status from the chat's staged files", async () => {
		const list = vi
			.spyOn(stagedApi, "getForkChatStagedFiles")
			.mockResolvedValue([MockForkChatStagedFileFailed]);
		renderContainer(["fork-staged-attachments"]);
		const error = MockForkChatStagedFileFailed.error ?? "";
		await waitFor(() =>
			expect(screen.getByText(error).textContent).toBe(error),
		);
		expect(list).toHaveBeenCalledWith(
			MockForkChatStagedFile.chat_id,
			expect.anything(),
		);
	});

	it("does not fetch the staged files with the experiment off", async () => {
		const list = vi
			.spyOn(stagedApi, "getForkChatStagedFiles")
			.mockResolvedValue([MockForkChatStagedFileDelivered]);
		renderContainer([]);
		expect(screen.getByText("Status unavailable").textContent).toBe(
			"Status unavailable",
		);
		expect(list).not.toHaveBeenCalled();
	});

	it("shows the staged files of a sent message in its bubble", async () => {
		vi.spyOn(stagedApi, "getForkChatStagedFiles").mockResolvedValue([
			MockForkChatStagedFilePending,
		]);
		renderContainer(
			["fork-staged-attachments"],
			<UserMessageContent
				displayState={deriveMessageDisplayState({
					message: MockForkStagedFileMessage,
					parsed: parsedMessage,
					hideActions: false,
					hasActiveStream: false,
					isAwaitingFirstStreamChunk: false,
				})}
				markdown={parsedMessage.markdown}
				isEditing={false}
				onImageClick={vi.fn()}
				onTextFileClick={vi.fn()}
				urlTransform={defaultUrlTransform}
			/>,
		);
		await waitFor(() =>
			expect(screen.getByText("Waiting for a workspace").textContent).toBe(
				"Waiting for a workspace",
			),
		);
		expect(screen.getByText(MockForkChatStagedFile.name).textContent).toBe(
			MockForkChatStagedFile.name,
		);
	});
});
