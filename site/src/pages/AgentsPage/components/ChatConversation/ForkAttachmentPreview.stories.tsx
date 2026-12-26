import type { Meta, StoryObj } from "@storybook/react-vite";
import { fireEvent, fn, userEvent, within } from "storybook/test";
import { reactRouterParameters } from "storybook-addon-remix-react-router";
import type { ChatFilePart } from "#/api/typesGenerated";
import {
	MockChatHtmlAttachment,
	MockChatHtmlFilePart,
	MockChatHtmlMessages,
	MockChatReplacedHtmlFilePart,
	MockChatVideoAttachment,
	MockChatVideoFilePart,
} from "#/testHelpers/forkChatAttachments";
import { withDashboardProvider } from "#/testHelpers/storybook";
import { getChatFileURL } from "../../utils/chatAttachments";
import { AttachmentBlock } from "./AttachmentBlocks";
import { FileProbeProvider } from "./FileProbeContext";
import { ForkAttachmentPreview } from "./ForkAttachmentPreview";
import { ForkFileProbeProvider } from "./ForkHtmlAttachmentViewer";
import { TurnAttachments } from "./TurnAttachments";

const meta: Meta<typeof ForkAttachmentPreview> = {
	title: "pages/AgentsPage/ChatConversation/ForkAttachmentPreview",
	component: ForkAttachmentPreview,
	decorators: [withDashboardProvider],
	args: {
		block: MockChatVideoFilePart,
		children: (
			<AttachmentBlock
				block={MockChatVideoFilePart}
				onImageClick={fn()}
				onTextFileClick={fn()}
				framePreview
			/>
		),
	},
};

export default meta;
type Story = StoryObj<typeof ForkAttachmentPreview>;

export const AttachedVideo: Story = {
	parameters: { experiments: ["fork-chat-todos"] },
};

export const ExperimentOff: Story = {};

export const ExpiredVideo: Story = {
	parameters: { experiments: ["fork-chat-todos"] },
	decorators: [
		(Story) => (
			<FileProbeProvider
				evictedFileIds={new Set([MockChatVideoFilePart.file_id])}
			>
				<Story />
			</FileProbeProvider>
		),
	],
};

export const AttachmentsMenu: Story = {
	parameters: { experiments: ["fork-chat-todos"] },
	render: () => <TurnAttachments attachments={[MockChatVideoAttachment]} />,
	play: async ({ canvasElement }) => {
		await userEvent.click(
			within(canvasElement).getByRole("button", { name: "Attachments (1)" }),
		);
	},
};

const htmlPageArgs = (block: ChatFilePart) => ({
	block,
	children: (
		<AttachmentBlock
			block={block}
			onImageClick={fn()}
			onTextFileClick={fn()}
			framePreview
		/>
	),
});

const htmlPageParameters = {
	experiments: ["fork-html-attachments"],
	reactRouter: reactRouterParameters({
		location: { pathParams: { agentId: "chat-html-1" } },
		routing: { path: "/agents/:agentId" },
	}),
};

const withHtmlMessages = (Story: React.FC) => (
	<ForkFileProbeProvider
		evictedFileIds={new Set()}
		entries={MockChatHtmlMessages}
	>
		<Story />
	</ForkFileProbeProvider>
);

// Storybook has no Coder server, so the frame does not load the page itself.
export const AttachedHtmlPage: Story = {
	args: htmlPageArgs(MockChatHtmlFilePart),
	parameters: htmlPageParameters,
	decorators: [withHtmlMessages],
};

export const ReplacedHtmlPage: Story = {
	args: htmlPageArgs(MockChatReplacedHtmlFilePart),
	parameters: htmlPageParameters,
	decorators: [withHtmlMessages],
};

// Two loads mean the page navigated away, so the viewer shows its closed
// state.
export const NavigatedAwayHtmlPage: Story = {
	args: htmlPageArgs(MockChatHtmlFilePart),
	parameters: htmlPageParameters,
	decorators: [withHtmlMessages],
	play: ({ canvasElement }) => {
		const frame = within(canvasElement).getByTitle("choices.html");
		fireEvent.load(frame);
		fireEvent.load(frame);
	},
};

export const HtmlPageExperimentOff: Story = {
	args: htmlPageArgs(MockChatHtmlFilePart),
	parameters: { ...htmlPageParameters, experiments: [] },
	decorators: [withHtmlMessages],
};

export const HtmlPageAttachmentsMenu: Story = {
	parameters: htmlPageParameters,
	decorators: [withHtmlMessages],
	render: () => <TurnAttachments attachments={[MockChatHtmlAttachment]} />,
	play: async ({ canvasElement }) => {
		await userEvent.click(
			within(canvasElement).getByRole("button", { name: "Attachments (1)" }),
		);
	},
};

const MockStoredFileParts = [
	{ name: "photo.png", media_type: "image/png" },
	{ name: "server.log", media_type: "text/plain" },
	{ name: "page.html", media_type: "text/html" },
].map((file) => ({
	...file,
	type: "file" as const,
	file_id: file.name,
	stored_file_size: 0,
}));

// The model cannot read these files, so each one is a download card, also a
// large image and a large text file.
export const StoredFiles: Story = {
	parameters: htmlPageParameters,
	render: () => (
		<div className="flex flex-col items-start gap-2">
			{MockStoredFileParts.map((block) => (
				<ForkAttachmentPreview key={block.name} {...htmlPageArgs(block)} />
			))}
		</div>
	),
};

export const StoredFilesAttachmentsMenu: Story = {
	parameters: htmlPageParameters,
	render: () => (
		<TurnAttachments
			attachments={MockStoredFileParts.map((file) => ({
				key: file.name,
				role: "user",
				file,
				href: getChatFileURL(file.file_id),
			}))}
		/>
	),
	play: async ({ canvasElement }) => {
		await userEvent.click(
			within(canvasElement).getByRole("button", { name: "Attachments (3)" }),
		);
	},
};
