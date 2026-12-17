// This file is fork code for the fork-staged-attachments experiment.

import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, userEvent, within } from "storybook/test";
import { defaultUrlTransform } from "streamdown";
import { forkChatStagedFilesKey } from "#/api/queries/forkStagedFiles";
import type { ForkChatStagedFile } from "#/api/typesGenerated";
import {
	MockForkChatStagedFile,
	MockForkChatStagedFileDelivered,
	MockForkChatStagedFileFailed,
	MockForkChatStagedFilePending,
	MockForkStagedFileMessage,
} from "#/testHelpers/forkStagedFiles";
import { withDashboardProvider } from "#/testHelpers/storybook";
import { ForkStagedMessageFileChips } from "./ForkStagedMessageFiles";
import {
	type ForkStagedFileRetry,
	getForkStagedMessageFiles,
} from "./forkStagedMessageFiles";
import { deriveMessageDisplayState } from "./messageHelpers";
import { parseMessageContent } from "./messageParsing";
import { UserMessageContent } from "./UserMessageContent";

const parts = getForkStagedMessageFiles(MockForkStagedFileMessage)?.parts ?? [];

const filesById = (file: ForkChatStagedFile) => new Map([[file.id, file]]);

const meta: Meta<typeof ForkStagedMessageFileChips> = {
	title: "pages/AgentsPage/ChatConversation/ForkStagedMessageFiles",
	component: ForkStagedMessageFileChips,
	args: { parts, files: filesById(MockForkChatStagedFilePending) },
};

export default meta;
type Story = StoryObj<typeof ForkStagedMessageFileChips>;

export const Waiting: Story = {};

export const Copying: Story = {
	args: {
		files: filesById({ ...MockForkChatStagedFile, state: "delivering" }),
	},
};

export const Delivered: Story = {
	args: { files: filesById(MockForkChatStagedFileDelivered) },
	play: async ({ canvasElement }) => {
		const canvas = within(canvasElement);
		await userEvent.hover(canvas.getByRole("button", { name: /archive\.zip/ }));
		await within(canvasElement.ownerDocument.body).findAllByText(
			MockForkChatStagedFileDelivered.delivered_path ?? "",
		);
	},
};

export const Failed: Story = {
	args: { files: filesById(MockForkChatStagedFileFailed), onRetry: fn() },
};

/** A failed file whose retry is in flight. */
export const Retrying: Story = {
	args: {
		files: filesById(MockForkChatStagedFileFailed),
		retries: new Map<string, ForkStagedFileRetry>([
			[MockForkChatStagedFile.id, { status: "pending" }],
		]),
		onRetry: fn(),
	},
};

/** A failed file whose retry the server refused. */
export const RetryRefused: Story = {
	args: {
		files: filesById(MockForkChatStagedFileFailed),
		retries: new Map<string, ForkStagedFileRetry>([
			[
				MockForkChatStagedFile.id,
				{
					status: "error",
					error: "The chat now uses another workspace. Upload the file again.",
				},
			],
		]),
		onRetry: fn(),
	},
};

export const Loading: Story = {
	args: { files: undefined },
};

export const ListFailed: Story = {
	args: { files: undefined, listFailed: true },
};

export const NoLongerStaged: Story = {
	args: { files: new Map() },
};

const parsed = parseMessageContent(MockForkStagedFileMessage.content);

/** A sent message with a staged file, as the timeline shows it. */
export const InMessage: StoryObj<typeof UserMessageContent> = {
	render: () => (
		<UserMessageContent
			displayState={deriveMessageDisplayState({
				message: MockForkStagedFileMessage,
				parsed,
				hideActions: false,
				hasActiveStream: false,
				isAwaitingFirstStreamChunk: false,
			})}
			markdown={parsed.markdown}
			isEditing={false}
			onImageClick={fn()}
			onTextFileClick={fn()}
			urlTransform={defaultUrlTransform}
		/>
	),
	decorators: [withDashboardProvider],
	parameters: {
		experiments: ["fork-staged-attachments"],
		queries: [
			{
				key: forkChatStagedFilesKey(MockForkStagedFileMessage.chat_id),
				data: { files: [MockForkChatStagedFilePending], requestSeq: 0 },
			},
		],
	},
};

/** A sent message whose staged file failed to copy, with its retry button. */
export const InMessageFailed: StoryObj<typeof UserMessageContent> = {
	...InMessage,
	parameters: {
		experiments: ["fork-staged-attachments"],
		queries: [
			{
				key: forkChatStagedFilesKey(MockForkStagedFileMessage.chat_id),
				data: { files: [MockForkChatStagedFileFailed], requestSeq: 0 },
			},
		],
	},
};

/**
 * A sent message with a staged file while the experiment is off. A delivered
 * list left in the cache shows no path.
 */
export const InMessageExperimentOff: StoryObj<typeof UserMessageContent> = {
	...InMessage,
	parameters: {
		experiments: [],
		queries: [
			{
				key: forkChatStagedFilesKey(MockForkStagedFileMessage.chat_id),
				data: { files: [MockForkChatStagedFileDelivered], requestSeq: 0 },
			},
		],
	},
};
