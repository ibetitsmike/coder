import type { Meta, StoryObj } from "@storybook/react-vite";
import { fn, userEvent, within } from "storybook/test";
import { MockInlineCommentSource } from "#/testHelpers/forkVersionedParts";
import { withDashboardProvider } from "#/testHelpers/storybook";
import { ForkInlineCommentSelection } from "./ForkInlineCommentSelection";

const [sourcePart] = MockInlineCommentSource.content ?? [];
const sourceText = sourcePart?.type === "text" ? sourcePart.text : "";

const meta: Meta<typeof ForkInlineCommentSelection> = {
	title: "pages/AgentsPage/ChatConversation/ForkInlineCommentSelection",
	component: ForkInlineCommentSelection,
	decorators: [withDashboardProvider],
	parameters: { experiments: ["fork-versioned-parts"] },
	args: { chatInputRef: { current: { addInlineComment: fn() } } },
	render: (args) => (
		<div className="p-4">
			<ForkInlineCommentSelection {...args} />
			<div
				data-fork-source-message={MockInlineCommentSource.id}
				data-fork-source-part={0}
			>
				<p>{sourceText}</p>
			</div>
		</div>
	),
};

export default meta;
type Story = StoryObj<typeof ForkInlineCommentSelection>;

const selectQuote = (canvasElement: HTMLElement) => {
	const node = within(canvasElement).getByText(sourceText, {
		normalizer: (value) => value,
	}).firstChild;
	const start = sourceText.lastIndexOf("Use staging.");
	if (node) {
		document
			.getSelection()
			?.setBaseAndExtent(node, start, node, start + "Use staging.".length);
	}
};

export const Selected: Story = {
	play: ({ canvasElement }) => selectQuote(canvasElement),
};

export const Writing: Story = {
	play: async ({ canvasElement }) => {
		selectQuote(canvasElement);
		const body = within(canvasElement.ownerDocument.body);
		await userEvent.click(await body.findByRole("button", { name: "Comment" }));
	},
};

export const ExperimentOff: Story = {
	parameters: { experiments: [] },
	play: ({ canvasElement }) => selectQuote(canvasElement),
};

export const ReadOnly: Story = {
	args: { isReadOnly: true },
	play: ({ canvasElement }) => selectQuote(canvasElement),
};
