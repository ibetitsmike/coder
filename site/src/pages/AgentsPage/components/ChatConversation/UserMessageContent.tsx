import { cn } from "cn";
import type { UrlTransform } from "streamdown";
import { getSkillAlias } from "../../utils/skillAliases";
import {
	type AttachmentGallery,
	AttachmentGalleryProvider,
} from "../attachmentGallery";
import type { InlineNode } from "../ChatElements/inlineNodes";
import { Message, MessageContent } from "../ChatElements/Message";
import { Response } from "../ChatElements/Response";
import { parseAsyncAnswer } from "../ChatElements/tools/asyncAnswer";
import { FileReferenceChip } from "../ChatMessageInput/FileReferenceChip";
import {
	getFileReferenceDisplay,
	hasInlineContentAfter,
	hasInlineContentBefore,
	type InlinePart,
} from "../ChatMessageInput/fileReferenceDisplay";
import { SkillChip } from "../ChatMessageInput/SkillChip";
import {
	AttachmentBlock,
	type PreviewTextAttachment,
} from "./AttachmentBlocks";
import {
	ForkMessageHeader,
	useForkFamilyMessage,
} from "./ForkFamilyMessageHeader";
import type {
	MessageDisplayState,
	UserInlineRenderBlock,
} from "./messageHelpers";
import { WorkspaceFileChip } from "./WorkspaceFileChip";

const getInlineParts = (
	blocks: readonly UserInlineRenderBlock[],
): InlinePart[] => {
	return blocks.map((block) => {
		if (block.type === "response") {
			return { type: "text", text: block.text };
		}
		return { type: "chip" };
	});
};

const renderUserChip = (
	inlineParts: readonly InlinePart[],
	block: Exclude<UserInlineRenderBlock, { type: "response" }>,
	index: number,
): InlineNode => {
	const chipClassName = cn(
		hasInlineContentBefore(inlineParts, index) && "ml-1",
		hasInlineContentAfter(inlineParts, index) && "mr-1",
	);
	if (block.type === "skill-invocation") {
		return {
			element: (
				<SkillChip
					source={block.skill_source}
					name={block.skill_name}
					className={chipClassName}
				/>
			),
			text: getSkillAlias(block.skill_source, block.skill_name),
		};
	}

	const { title } = getFileReferenceDisplay({
		fileName: block.file_name,
		startLine: block.start_line,
		endLine: block.end_line,
	});
	return {
		element: (
			<FileReferenceChip
				fileName={block.file_name}
				startLine={block.start_line}
				endLine={block.end_line}
				className={chipClassName}
			/>
		),
		text: title,
	};
};

// At the bubble's top or bottom edge, the padding stands in for the
// half-leading of the message text so files sit as far from the edge as text.
const FileRow: React.FC<React.PropsWithChildren> = ({ children }) => (
	<div className="flex flex-wrap gap-2 first:pt-1.5 last:pb-1.5">
		{children}
	</div>
);

const getUserMessageParts = (blocks: readonly UserInlineRenderBlock[]) => {
	const inlineParts = getInlineParts(blocks);
	return blocks.map((block, index) =>
		block.type === "response"
			? block.text
			: renderUserChip(inlineParts, block, index),
	);
};

// An async question answer starts with a line that names the call for the
// model.
const splitAsyncAnswer = (
	blocks: readonly UserInlineRenderBlock[],
): { isAsyncAnswer: boolean; blocks: readonly UserInlineRenderBlock[] } => {
	const [firstBlock, ...restBlocks] = blocks;
	if (firstBlock?.type !== "response") {
		return { isAsyncAnswer: false, blocks };
	}
	const answer = parseAsyncAnswer(firstBlock.text);
	if (!answer) {
		return { isAsyncAnswer: false, blocks };
	}
	return {
		isAsyncAnswer: true,
		blocks: [{ ...firstBlock, text: answer.body }, ...restBlocks],
	};
};

export const UserMessageContent: React.FC<{
	displayState: MessageDisplayState;
	markdown: string;
	isEditing: boolean;
	attachmentGallery: AttachmentGallery;
	onImageClick: (src: string, trigger: HTMLButtonElement) => void;
	onTextFileClick: (
		attachment: PreviewTextAttachment,
		trigger: HTMLButtonElement,
	) => void;
	urlTransform: UrlTransform;
}> = ({
	displayState,
	markdown,
	isEditing,
	attachmentGallery,
	onImageClick,
	onTextFileClick,
	urlTransform,
}) => {
	const inlineContent = useForkFamilyMessage(
		displayState.userInlineContent,
		splitAsyncAnswer,
		displayState.forkParts,
	);
	const body = (
		<Response
			className="whitespace-normal"
			preserveLineBreaks
			urlTransform={urlTransform}
		>
			{inlineContent.blocks.length > 0
				? getUserMessageParts(inlineContent.blocks)
				: markdown}
		</Response>
	);
	return (
		<Message className="w-fit max-w-[min(80vw,80%)]">
			<MessageContent
				className={cn(
					"rounded-lg border bg-surface-secondary px-3 py-2 font-sans shadow-xs transition-shadow",
					isEditing &&
						"border-surface-secondary shadow-(--shadow-border-warning)",
				)}
			>
				<div className="flex flex-col gap-2">
					<ForkMessageHeader content={inlineContent} />
					{displayState.hasUserMessageBody &&
						(inlineContent.isAsyncAnswer ? (
							<div>
								<span className="block text-xs text-content-secondary">
									Answer
								</span>
								{body}
							</div>
						) : (
							body
						))}
					{displayState.hasFileBlocks && (
						<AttachmentGalleryProvider
							gallery={attachmentGallery}
							order={displayState.userFileBlocks}
						>
							<FileRow>
								{displayState.userFileBlocks.map((block, index) => (
									<AttachmentBlock
										key={`user-file-${block.file_id ?? index}`}
										block={block}
										onImageClick={onImageClick}
										onTextFileClick={onTextFileClick}
									/>
								))}
							</FileRow>
						</AttachmentGalleryProvider>
					)}
					{displayState.hasWorkspaceFileReferences && (
						<FileRow>
							{displayState.workspaceFileBlocks.map((block, index) => (
								<WorkspaceFileChip
									key={`workspace-file-${block.workspace_file_path}-${index}`}
									name={block.workspace_file_name}
									path={block.workspace_file_path}
									size={block.workspace_file_size}
								/>
							))}
						</FileRow>
					)}
				</div>
			</MessageContent>
		</Message>
	);
};
