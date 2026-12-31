import { memo, useState } from "react";
import { useQuery } from "react-query";
import type { UrlTransform } from "streamdown";
import { preferenceSettings } from "#/api/queries/users";
import type * as TypesGen from "#/api/typesGenerated";
import { ReadFilesTool } from "../ChatElements/tools/ReadFilesTool";
import {
	getReadFileToolData,
	ReadFileTool,
} from "../ChatElements/tools/ReadFileTool";
import type { SubagentVariant } from "../ChatElements/tools/subagentDescriptor";
import { Tool } from "../ChatElements/tools/Tool";
import { ToolCall } from "../ChatElements/tools/ToolCall";
import {
	AttachmentBlock,
	type PreviewTextAttachment,
} from "./AttachmentBlocks";
import {
	type BlockRow,
	prepareBlockRows,
	type StepBlockRow,
} from "./blockRows";
import { ForkAttachmentPreview } from "./ForkAttachmentPreview";
import { ForkResponseSource } from "./ForkInlineCommentSources";
import { withForkNestedCalls } from "./ForkNestedCalls";
import { ReasoningDisclosure, ResponseBlock } from "./MessageText";
import type { MergedTool, RenderBlock } from "./types";

const ReadFileTimelineBlock = memo<{
	tools: readonly [MergedTool, ...MergedTool[]];
}>(({ tools }) => {
	const [expanded, setExpanded] = useState(false);
	const [firstTool] = tools;
	if (tools.length === 1) {
		const readFile = getReadFileToolData(firstTool);
		return (
			<ToolCall.PolicyProvider hookRewritten={firstTool.hookRewritten ?? false}>
				<div data-tool-call="">
					<ReadFileTool
						{...readFile}
						status={firstTool.status}
						expanded={expanded}
						onExpandedChange={setExpanded}
					/>
				</div>
			</ToolCall.PolicyProvider>
		);
	}

	return (
		<ReadFilesTool
			tools={tools}
			expanded={expanded}
			onExpandedChange={setExpanded}
		/>
	);
});

/** Rendering context shared by transcript and preview steps, without action handlers. */
export type StepListEnvironment = {
	organizationId: string;
	subagentTitles: Map<string, string>;
	subagentVariants: Map<string, SubagentVariant>;
	showDesktopPreviews?: boolean;
	subagentStatusOverrides?: Map<string, TypesGen.ChatStatus>;
	mcpServers: readonly TypesGen.MCPServerConfig[];
	urlTransform: UrlTransform;
};

type StepRowEnvironment = StepListEnvironment & {
	isStreaming: boolean;
	preferences?: TypesGen.UserPreferenceSettings;
	onImplementPlan?: () => Promise<void> | void;
	onSendAskUserQuestionResponse?: (message: string) => Promise<void> | void;
	isChatCompleted?: boolean;
	latestAskUserQuestion?: MergedTool;
	dockedAskUserQuestion?: MergedTool;
	askUserQuestionResponseTextByTool?: ReadonlyMap<MergedTool, string>;
	isLatestAskUserQuestionAnswered?: boolean;
};

type BlockRowEnvironment = StepRowEnvironment & {
	isLatestAskUserQuestionAnswered: boolean;
	onImageClick: (src: string, trigger: HTMLButtonElement) => void;
	onTextFileClick: (
		attachment: PreviewTextAttachment,
		trigger: HTMLButtonElement,
	) => void;
};

type StepRowProps = {
	row: StepBlockRow;
	environment: StepRowEnvironment;
};

/** Renders a reasoning, read, or tool step in the transcript or its preview. */
export const StepRow: React.FC<StepRowProps> = ({ row, environment }) => {
	const { preferences } = environment;
	switch (row.type) {
		case "thinking":
			return (
				<ReasoningDisclosure
					id={row.key}
					text={row.text}
					isStreaming={row.isStreaming}
					urlTransform={environment.urlTransform}
					thinkingDisplayMode={preferences?.thinking_display_mode || "auto"}
				/>
			);
		case "reads":
			return <ReadFileTimelineBlock tools={row.tools} />;
		case "tool": {
			const { tool } = row;
			return (
				<Tool
					organizationId={environment.organizationId}
					name={tool.name}
					toolCallId={tool.id}
					args={tool.args}
					result={tool.result}
					reasoning={tool.reasoning}
					status={tool.status}
					isError={tool.isError}
					isMedia={tool.isMedia}
					killedBySignal={tool.killedBySignal}
					shellToolDisplayMode={
						preferences?.shell_tool_display_mode || "always_collapsed"
					}
					codeDiffDisplayMode={preferences?.code_diff_display_mode || "auto"}
					subagentTitles={environment.subagentTitles}
					subagentVariants={environment.subagentVariants}
					showDesktopPreviews={environment.showDesktopPreviews}
					subagentStatusOverrides={
						environment.isStreaming
							? environment.subagentStatusOverrides
							: undefined
					}
					mcpServerConfigId={tool.mcpServerConfigId}
					mcpServers={environment.mcpServers}
					onImplementPlan={environment.onImplementPlan}
					onSendAskUserQuestionResponse={
						environment.onSendAskUserQuestionResponse
					}
					isChatCompleted={environment.isChatCompleted}
					isLatestAskUserQuestion={
						tool === environment.latestAskUserQuestion &&
						!environment.isLatestAskUserQuestionAnswered
					}
					isDockedAskUserQuestion={tool === environment.dockedAskUserQuestion}
					previousResponseText={environment.askUserQuestionResponseTextByTool?.get(
						tool,
					)}
					modelIntent={tool.modelIntent}
					parsedCommands={tool.parsedCommands}
					startedAt={tool.startedAt}
					hookRewritten={tool.hookRewritten}
					providerExecuted={tool.providerExecuted}
					foundPages={tool.foundPages}
				/>
			);
		}
		default: {
			const _exhaustive: never = row;
			return _exhaustive;
		}
	}
};

type MessageBlockRowProps = {
	row: BlockRow;
	/** Fork: the block of a response row, which inline comments quote. */
	responseBlock: RenderBlock | undefined;
	environment: BlockRowEnvironment;
};

const MessageBlockRow: React.FC<MessageBlockRowProps> = ({
	row,
	responseBlock,
	environment,
}) => {
	switch (row.type) {
		case "response": {
			const response = (
				<ResponseBlock
					text={row.text}
					isStreaming={row.isStreaming}
					streamKey={row.key}
					urlTransform={environment.urlTransform}
				/>
			);
			return responseBlock ? (
				<ForkResponseSource block={responseBlock}>
					{response}
				</ForkResponseSource>
			) : (
				response
			);
		}
		case "file-reference":
			return (
				<div className="my-1 flex items-start gap-2 rounded-md border border-content-link/20 bg-content-link/5 px-2.5 py-1.5">
					<span className="shrink-0 text-xs text-content-link">
						{row.block.file_name}:
						{row.block.start_line === row.block.end_line
							? row.block.start_line
							: `${row.block.start_line}\u2013${row.block.end_line}`}
					</span>
				</div>
			);
		case "file":
			return (
				<ForkAttachmentPreview block={row.block}>
					<AttachmentBlock
						block={row.block}
						onImageClick={environment.onImageClick}
						onTextFileClick={environment.onTextFileClick}
						framePreview
					/>
				</ForkAttachmentPreview>
			);
		default:
			return <StepRow row={row} environment={environment} />;
	}
};

/** A message's blocks and tools, with what their rows render with. */
export type BlockListProps = Omit<BlockRowEnvironment, "preferences"> & {
	blocks: readonly RenderBlock[];
	tools: readonly MergedTool[];
};

/**
 * Renders a message's blocks as prepared rows, for durable messages and the
 * live assistant turn alike, so both stay in sync.
 */
const BlockListView: React.FC<BlockListProps> = ({
	blocks,
	tools,
	isStreaming,
	...environment
}) => {
	const preferences = useQuery(preferenceSettings()).data;
	const rowEnvironment = { ...environment, isStreaming, preferences };
	const rows = prepareBlockRows(blocks, tools, { isStreaming });
	// Every response block has one row, in the same order.
	const responseBlocks = blocks.filter((block) => block.type === "response");
	const responseBlockByKey = new Map(
		rows
			.filter((row) => row.type === "response")
			.map((row, index) => [row.key, responseBlocks[index]]),
	);

	return (
		<>
			{rows.map((row) => (
				<MessageBlockRow
					key={row.key}
					row={row}
					responseBlock={responseBlockByKey.get(row.key)}
					environment={rowEnvironment}
				/>
			))}
		</>
	);
};

export const BlockList = withForkNestedCalls(BlockListView);
