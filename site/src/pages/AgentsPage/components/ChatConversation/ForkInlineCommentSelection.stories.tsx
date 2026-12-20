import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, userEvent, within } from "storybook/test";
import { MockInlineCommentSource } from "#/testHelpers/forkVersionedParts";
import { withDashboardProvider } from "#/testHelpers/storybook";
import { ForkInlineCommentSelection } from "./ForkInlineCommentSelection";
import { ForkResponseSource } from "./ForkInlineCommentSources";
import { ResponseBlock } from "./MessageText";
import { parseMessagesWithMergedTools } from "./messageParsing";

const [sourceEntry] = parseMessagesWithMergedTools([MockInlineCommentSource]);
const [sourceBlock] = sourceEntry.parsed.blocks;
const repeatedParagraph = "If staging is down, Use staging. again later.";

const meta: Meta<typeof ForkInlineCommentSelection> = {
	title: "pages/AgentsPage/ChatConversation/ForkInlineCommentSelection",
	component: ForkInlineCommentSelection,
	decorators: [withDashboardProvider],
	parameters: { experiments: ["fork-versioned-parts"] },
	args: { chatInputRef: { current: { addInlineComment: fn() } } },
	// The reply renders as the timeline renders it.
	render: (args) => (
		<div className="p-4">
			<ForkInlineCommentSelection {...args} />
			{sourceBlock?.type === "response" && (
				<ForkResponseSource block={sourceBlock}>
					<ResponseBlock
						text={sourceBlock.text}
						isStreaming={false}
						streamKey="story"
					/>
				</ForkResponseSource>
			)}
		</div>
	),
};

export default meta;
type Story = StoryObj<typeof ForkInlineCommentSelection>;

/** Selects the second "Use staging." of the reply. */
const selectQuote = async (canvasElement: HTMLElement) => {
	const node = (await within(canvasElement).findByText(repeatedParagraph))
		.firstChild;
	const start = repeatedParagraph.indexOf("Use staging.");
	if (node) {
		document
			.getSelection()
			?.setBaseAndExtent(node, start, node, start + "Use staging.".length);
	}
};

const startWriting = async (canvasElement: HTMLElement) => {
	await selectQuote(canvasElement);
	const body = within(canvasElement.ownerDocument.body);
	await userEvent.click(await body.findByRole("button", { name: "Comment" }));
};

const phone = {
	globals: { viewport: { value: "iphone12", isRotated: false } },
	parameters: { pixel: { matrix: { viewports: ["phone"] } } },
} satisfies Story;

export const Selected: Story = {
	play: ({ canvasElement }) => selectQuote(canvasElement),
};

export const Writing: Story = {
	play: ({ canvasElement }) => startWriting(canvasElement),
};

/** On a phone, Comment sits under the selection a touch made. */
export const PhoneSelected: Story = {
	...phone,
	play: ({ canvasElement }) => selectQuote(canvasElement),
};

export const PhoneWriting: Story = {
	...phone,
	play: ({ canvasElement }) => startWriting(canvasElement),
};

export const ExperimentOff: Story = {
	parameters: { experiments: [] },
	play: ({ canvasElement }) => selectQuote(canvasElement),
};

export const ReadOnly: Story = {
	args: { isReadOnly: true },
	play: ({ canvasElement }) => selectQuote(canvasElement),
};
