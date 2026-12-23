import { TerminalIcon } from "lucide-react";
import { createContext, useContext, useState } from "react";
import { Button } from "#/components/Button/Button";
import { ToolCall } from "../ChatElements/tools/ToolCall";
import type { BlockListProps } from "./MessageBlocks";
import type { MergedTool } from "./types";
import { UNCOLLAPSIBLE_TOOLS } from "./workingBlockGrouping";

type NestedBlockList = {
	BlockList: React.FC<BlockListProps>;
	props: BlockListProps;
};

const NestedBlockListContext = createContext<NestedBlockList | null>(null);

/**
 * Lets the bash card of a block list render its nested calls with the same
 * block list, so they get the cards and handlers of flat calls. A parameter
 * instead of an import avoids an import cycle.
 */
export const withForkNestedCalls = (
	View: React.FC<BlockListProps>,
): React.FC<BlockListProps> => {
	const BlockList: React.FC<BlockListProps> = (props) => (
		<NestedBlockListContext value={{ BlockList, props }}>
			<View {...props} />
		</NestedBlockListContext>
	);
	return BlockList;
};

/** A group of more calls starts collapsed. */
const EXPANDED_CALL_LIMIT = 20;
/** Older failed calls fold away, and the header counts them. */
const PINNED_FAILURE_LIMIT = 20;
/** A script can make thousands of calls, so an expanded group shows a part. */
const SHOWN_CALL_STEP = 100;

const isFailure = (tool: MergedTool): boolean =>
	tool.status === "error" && !UNCOLLAPSIBLE_TOOLS.has(tool.name);

/** The calls that need the reader's attention, so they always show. */
const getPinnedTools = (
	tools: readonly MergedTool[],
): ReadonlySet<MergedTool> => {
	const foldedFailures = new Set(
		tools.filter(isFailure).slice(0, -PINNED_FAILURE_LIMIT),
	);
	return new Set(
		tools.filter(
			(tool) =>
				(tool.status !== "completed" || UNCOLLAPSIBLE_TOOLS.has(tool.name)) &&
				!foldedFailures.has(tool),
		),
	);
};

const getGroupLabel = (tools: readonly MergedTool[]): string => {
	const count = tools.length.toLocaleString("en-US");
	const label = `${count} tool ${tools.length === 1 ? "call" : "calls"}`;
	const failureCount = tools.filter(isFailure).length;
	return failureCount > PINNED_FAILURE_LIMIT
		? `${label}, ${failureCount.toLocaleString("en-US")} failed`
		: label;
};

/**
 * Sequential reads share a group, so they fold into one row as flat calls do.
 * Every other call is a group of its own, so it keeps its state when the
 * calls around it change. That includes an open or failed read, which can be
 * the only one of its neighbors that shows.
 */
const groupReads = (tools: readonly MergedTool[]): MergedTool[][] => {
	const isPlainRead = (tool: MergedTool) =>
		tool.name === "read_file" && tool.status === "completed" && !tool.forkNote;
	const groups: MergedTool[][] = [];
	for (const tool of tools) {
		const last = groups.at(-1);
		if (last && isPlainRead(last[0]) && isPlainRead(tool)) {
			last.push(tool);
		} else {
			groups.push([tool]);
		}
	}
	return groups;
};

/** Quiet text under a card. Each note of the server is a line of its own. */
export const ForkCallNote: React.FC<{ children: string }> = ({ children }) => (
	<p className="m-0 whitespace-pre-line wrap-anywhere text-xs text-content-secondary">
		{children}
	</p>
);

type ForkNestedCallsProps = {
	toolCallId?: string;
};

/** The calls that a bash command made, under its card. */
export const ForkNestedCalls: React.FC<ForkNestedCallsProps> = ({
	toolCallId,
}) => {
	const nested = useContext(NestedBlockListContext);
	const [expandedChoice, setExpandedChoice] = useState<boolean>();
	const [shownCount, setShownCount] = useState(SHOWN_CALL_STEP);
	const bash = nested?.props.tools.find(({ id }) => id === toolCallId);
	const bashNote = bash?.forkNote && (
		<ForkCallNote>{bash.forkNote}</ForkCallNote>
	);
	const tools = bash?.forkNestedCalls;
	if (!nested || !tools) {
		return bashNote;
	}

	const { BlockList, props } = nested;
	const pinnedTools = getPinnedTools(tools);
	const canCollapse = pinnedTools.size < tools.length;
	const isExpanded = expandedChoice ?? tools.length <= EXPANDED_CALL_LIMIT;
	const firstTools = isExpanded ? tools.slice(0, shownCount) : [];
	const laterTools = tools.slice(firstTools.length);
	const laterPinnedTools = laterTools.filter((tool) => pinnedTools.has(tool));
	const hiddenCount = laterTools.length - laterPinnedTools.length;

	const renderTools = (shownTools: readonly MergedTool[]) =>
		groupReads(shownTools).map((group) => {
			const [{ id, forkNote }] = group;
			return (
				<div key={id} className="flex flex-col gap-1">
					<BlockList
						{...props}
						keyPrefix={`${props.keyPrefix}-${id}`}
						blocks={group.map((tool) => ({ type: "tool", id: tool.id }))}
						tools={group}
					/>
					{forkNote && <ForkCallNote>{forkNote}</ForkCallNote>}
				</div>
			);
		});

	return (
		<>
			<ToolCall.Root
				status="completed"
				hasContent={canCollapse}
				expanded={isExpanded}
				onExpandedChange={setExpandedChoice}
				className="mt-1.5 ml-2 flex flex-col gap-2 border-l pl-4"
			>
				<ToolCall.HeaderButton>
					<ToolCall.LeadingIcon>
						<TerminalIcon
							aria-hidden
							className="size-4 shrink-0 stroke-[1.5] text-current"
						/>
					</ToolCall.LeadingIcon>
					<ToolCall.Label>{getGroupLabel(tools)}</ToolCall.Label>
					<ToolCall.Chevron />
				</ToolCall.HeaderButton>
				{/* One list, so a card keeps its state when it changes its part. */}
				{[
					...renderTools(firstTools),
					isExpanded && hiddenCount > 0 && (
						<Button
							key="show-more"
							variant="subtle"
							size="sm"
							className="self-start"
							onClick={() => setShownCount(shownCount + SHOWN_CALL_STEP)}
						>
							{`Show more (${hiddenCount.toLocaleString("en-US")} hidden)`}
						</Button>
					),
					...renderTools(laterPinnedTools),
				]}
			</ToolCall.Root>
			{bashNote}
		</>
	);
};
