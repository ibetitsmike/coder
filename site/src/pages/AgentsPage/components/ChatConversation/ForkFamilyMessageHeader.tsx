// This file is fork code: it shows a message that message_family_chat, of the
// fork-family-messages experiment, delivered as one from its sender chat, and
// renders the origin and payloads of the parts of the fork-versioned-parts
// experiment, so UserMessageContent.tsx, an upstream file, only calls into it.

import type React from "react";
import type { ChatInlineCommentPayload } from "#/api/typesGenerated";
import { parseAsyncAnswer } from "../ChatElements/tools/asyncAnswer";
import { ForkChatLink } from "../ChatElements/tools/ForkChatLink";
import {
	type FamilyMessage,
	parseFamilyMessage,
} from "../ChatElements/tools/forkFamilyMessage";
import { useForkExperiment } from "../ChatElements/tools/forkToolUtils";
import {
	type ForkMessageParts,
	getForkAnswerBody,
	getForkOriginLabel,
	isForkUserOrigin,
} from "../ChatElements/tools/forkVersionedParts";
import { ForkInlineCommentList } from "./ForkInlineCommentSources";
import type { UserInlineRenderBlock } from "./messageHelpers";

type ForkFamilyMessageHeaderProps = {
	message: FamilyMessage;
};

/** Names the chat that sent a family message and links to it. */
const ForkFamilyMessageHeader: React.FC<ForkFamilyMessageHeaderProps> = ({
	message,
}) => (
	<div className="flex flex-wrap items-center gap-1 text-xs text-content-secondary">
		<span>Message from agent</span>
		<ForkChatLink chatId={message.fromChatId} className="text-xs opacity-100">
			{message.fromTitle}
		</ForkChatLink>
	</div>
);

type UserInlineContent = {
	isAsyncAnswer: boolean;
	blocks: readonly UserInlineRenderBlock[];
};

type ForkUserInlineContent = UserInlineContent & {
	familyMessage: FamilyMessage | undefined;
	/** Names where the message came from, or what its payload is. */
	label: string | undefined;
	/** The inline comments that lead the message, rendered with their quotes. */
	comments?: readonly ChatInlineCommentPayload[];
};

/** Shows the family header, or the label of the message's origin or payload. */
export const ForkMessageHeader: React.FC<{
	content: ForkUserInlineContent;
}> = ({ content }) => {
	if (content.familyMessage) {
		return <ForkFamilyMessageHeader message={content.familyMessage} />;
	}
	if (!content.label) {
		return null;
	}
	const label = (
		<span className="block text-xs text-content-secondary">
			{content.label}
		</span>
	);
	if (!content.comments) {
		return label;
	}
	return (
		<div className="flex flex-col gap-2">
			{label}
			<ForkInlineCommentList comments={content.comments} />
		</div>
	);
};

// An answer replaces the first block only when that block is exactly the
// part's text. Inline comments replace the start of the first block that is
// exactly their parts' text, and the rest of the block stays as the body. An
// edited answer keeps its prefix line after the comments, so that body can
// still be an answer. So the message shows each part once, from its payload or
// from its text.
const renderForkPayload = (
	blocks: readonly UserInlineRenderBlock[],
	parts: ForkMessageParts,
): Omit<ForkUserInlineContent, "familyMessage"> | undefined => {
	const [firstBlock, ...restBlocks] = blocks;
	const { payload } = parts;
	if (!payload || firstBlock?.type !== "response") {
		return undefined;
	}
	if (payload.kind === "question-answer") {
		if (firstBlock.text !== payload.text) {
			return undefined;
		}
		return {
			isAsyncAnswer: true,
			label: undefined,
			blocks: [
				{ ...firstBlock, text: getForkAnswerBody(payload.answer) },
				...restBlocks,
			],
		};
	}
	if (!firstBlock.text.startsWith(payload.text)) {
		return undefined;
	}
	// Drop only blank lines, so a note that opens with indented code keeps it.
	const rest = firstBlock.text
		.slice(payload.text.length)
		.replace(/^(?:[ \t]*\r?\n)+/, "")
		.trimEnd();
	const answer = rest ? parseAsyncAnswer(rest) : undefined;
	const remainder = answer?.body ?? rest;
	// An empty block list renders the whole message from its text, so a
	// message of comments alone keeps an empty block.
	const bodyBlocks =
		remainder || restBlocks.length === 0
			? [{ ...firstBlock, text: remainder }, ...restBlocks]
			: restBlocks;
	return {
		isAsyncAnswer: Boolean(answer),
		label:
			payload.comments.length === 1
				? "Comment on a quote"
				: "Comments on quotes",
		comments: payload.comments,
		blocks: bodyBlocks,
	};
};

/**
 * A family message body skips splitAsyncAnswer, so it is never labelled as an
 * answer, and so does text that another chat or an integration sent.
 */
export const useForkFamilyMessage = (
	blocks: readonly UserInlineRenderBlock[],
	splitAsyncAnswer: (
		blocks: readonly UserInlineRenderBlock[],
	) => UserInlineContent,
	parts: ForkMessageParts,
): ForkUserInlineContent => {
	const isFamilyEnabled = useForkExperiment("fork-family-messages");
	const isPartsEnabled = useForkExperiment("fork-versioned-parts");
	const [firstBlock, ...restBlocks] = blocks;
	const familyMessage =
		isFamilyEnabled &&
		firstBlock?.type === "response" &&
		parts.mayBeFamilyMessage
			? parseFamilyMessage(firstBlock.text)
			: undefined;
	if (familyMessage && firstBlock?.type === "response") {
		return {
			familyMessage,
			label: undefined,
			isAsyncAnswer: false,
			blocks: [{ ...firstBlock, text: familyMessage.body }, ...restBlocks],
		};
	}
	const originLabel = isPartsEnabled
		? getForkOriginLabel(parts.origins)
		: undefined;
	if (!isForkUserOrigin(parts.origin)) {
		return {
			familyMessage: undefined,
			label: originLabel,
			isAsyncAnswer: false,
			blocks,
		};
	}
	const rendered = isPartsEnabled
		? renderForkPayload(blocks, parts)
		: undefined;
	if (rendered) {
		return { ...rendered, familyMessage: undefined };
	}
	return {
		...splitAsyncAnswer(blocks),
		familyMessage: undefined,
		label: undefined,
	};
};
