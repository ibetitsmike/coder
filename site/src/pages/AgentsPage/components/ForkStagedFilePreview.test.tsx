// This file is fork code for the fork-staged-attachments experiment.

import { fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { beforeAll, describe, expect, it, vi } from "vitest";
import { AppProviders } from "#/AppProviders";
import { MaxChatFileSizeBytes } from "#/api/typesGenerated";
import { createMockFile } from "#/testHelpers/files";
import { MockForkChatStagedFile } from "#/testHelpers/forkStagedFiles";
import type { ForkStagedFileEntry } from "../hooks/useForkStagedFiles";
import { buildChatInputContent } from "../utils/chatInputContent";
import { AgentChatInput } from "./AgentChatInput";
import { buildPendingContent } from "./ChatConversation/pendingContent";
import {
	ForkStagedFilePreview,
	type ForkStagedFilesProps,
} from "./ForkStagedFilePreview";

vi.mock("#/modules/dashboard/useDashboard", () => ({
	useDashboard: () => ({
		organizations: [],
	}),
}));

beforeAll(() => {
	Object.defineProperty(Range.prototype, "getBoundingClientRect", {
		configurable: true,
		value: () => new DOMRect(0, 0, 1, 16),
	});
});

const stagedEntry: ForkStagedFileEntry = {
	id: MockForkChatStagedFile.id,
	name: MockForkChatStagedFile.name,
	status: "staged",
};

const failedEntry: ForkStagedFileEntry = {
	id: "upload-1",
	name: "report.pdf",
	status: "error",
	error: "File is larger than the staged file limit.",
};

const stagedFilesProps = (
	props: Partial<ForkStagedFilesProps> = {},
): ForkStagedFilesProps => ({
	entries: [],
	onStage: vi.fn(),
	onRetry: vi.fn(),
	onRemove: vi.fn(),
	...props,
});

const renderComposer = (
	forkStagedFiles: ForkStagedFilesProps,
	onAttach = vi.fn(),
) =>
	render(
		<AppProviders>
			<AgentChatInput
				onSend={vi.fn()}
				onAttach={onAttach}
				attachments={[]}
				isDisabled={false}
				isLoading={false}
				selectedModel="model-config-1"
				onModelChange={vi.fn()}
				modelOptions={[
					{
						id: "model-config-1",
						provider: "openai",
						model: "gpt-4o",
						displayName: "GPT-4o",
					},
				]}
				modelSelectorPlaceholder="Select model"
				hasModelOptions
				canConfigureAgentSetup={false}
				initialValue=""
				onContentChange={vi.fn()}
				planModeEnabled={false}
				onPlanModeToggle={vi.fn()}
				isModelCatalogLoading={false}
				forkStagedFiles={forkStagedFiles}
			/>
		</AppProviders>,
		{ wrapper: MemoryRouter },
	);

const dropFiles = (files: File[]) => {
	fireEvent.drop(screen.getByRole("textbox", { name: "Chat message" }), {
		dataTransfer: { files },
	});
};

describe("AgentChatInput with staged files", () => {
	it("stages files the chat cannot take inline", () => {
		const onAttach = vi.fn();
		const props = stagedFilesProps();
		renderComposer(props, onAttach);

		const zip = createMockFile("archive.zip", "application/zip");
		const largePdf = createMockFile(
			"manual.pdf",
			"application/pdf",
			MaxChatFileSizeBytes + 1,
		);
		const largePng = createMockFile(
			"photo.png",
			"image/png",
			MaxChatFileSizeBytes + 1,
		);
		dropFiles([zip, largePdf, largePng]);

		expect(props.onStage).toHaveBeenCalledWith([zip, largePdf]);
		expect(onAttach).toHaveBeenCalledWith([largePng]);
	});

	it("attaches every file inline when staging is off", () => {
		const onAttach = vi.fn();
		renderComposer(stagedFilesProps({ onStage: undefined }), onAttach);

		const largePdf = createMockFile(
			"manual.pdf",
			"application/pdf",
			MaxChatFileSizeBytes + 1,
		);
		dropFiles([largePdf]);

		expect(onAttach).toHaveBeenCalledWith([largePdf]);
	});

	it("sends a message with only a staged file", () => {
		renderComposer(stagedFilesProps({ entries: [stagedEntry] }));

		expect(screen.getByRole("button", { name: "Send" })).toBeEnabled();
	});

	it("waits for a staging upload before it sends", () => {
		renderComposer(
			stagedFilesProps({
				entries: [{ ...stagedEntry, status: "uploading", progress: 0.5 }],
			}),
		);

		expect(screen.getByText("Staging 50%")).toBeVisible();
		expect(screen.getByRole("button", { name: "Send" })).toBeDisabled();
	});
});

describe("ForkStagedFilePreview", () => {
	it("retries and removes a failed file", async () => {
		const user = userEvent.setup();
		const props = stagedFilesProps({ entries: [failedEntry] });
		render(<ForkStagedFilePreview {...props} />);

		expect(screen.getByText(failedEntry.error ?? "")).toBeVisible();
		await user.click(screen.getByRole("button", { name: "Retry report.pdf" }));
		await user.click(screen.getByRole("button", { name: "Remove report.pdf" }));

		expect(props.onRetry).toHaveBeenCalledWith(failedEntry.id);
		expect(props.onRemove).toHaveBeenCalledWith(failedEntry.id);
	});

	it("offers no retry for a staged file", () => {
		render(
			<ForkStagedFilePreview
				{...stagedFilesProps({ entries: [stagedEntry] })}
			/>,
		);

		expect(
			screen.queryByRole("button", { name: `Retry ${stagedEntry.name}` }),
		).toBeNull();
		expect(
			screen.getByText("Copied to the workspace once the chat has one"),
		).toBeVisible();
	});

	it("shows a list error and reloads the list", async () => {
		const user = userEvent.setup();
		const onReload = vi.fn();
		render(
			<ForkStagedFilePreview
				{...stagedFilesProps({ listError: "Network error", onReload })}
			/>,
		);

		expect(screen.getByRole("alert")).toHaveTextContent(
			"Staged files could not load: Network error",
		);
		await user.click(
			screen.getByRole("button", { name: "Reload staged files" }),
		);

		expect(onReload).toHaveBeenCalledOnce();
	});

	it("renders nothing without files or an error", () => {
		const { container } = render(
			<ForkStagedFilePreview {...stagedFilesProps()} />,
		);

		expect(container).toBeEmptyDOMElement();
	});
});

describe("staged file message parts", () => {
	it("adds a part per staged file after the text", () => {
		expect(
			buildChatInputContent({
				message: "see attached",
				forkStagedFileIds: [MockForkChatStagedFile.id],
			}),
		).toEqual({
			content: [
				{ type: "text", text: "see attached" },
				{ type: "fork-staged-file", file_id: MockForkChatStagedFile.id },
			],
			hasContent: true,
		});
	});

	it("keeps a staged file part in the pending message", () => {
		expect(
			buildPendingContent({
				requestContent: [
					{ type: "fork-staged-file", file_id: MockForkChatStagedFile.id },
				],
			}),
		).toEqual([
			{ type: "fork-staged-file", file_id: MockForkChatStagedFile.id },
		]);
	});
});
