// This file is fork code: it shows a message that message_family_chat, of the
// fork-family-messages experiment, delivered as one from its sender chat, and
// renders the origin and payloads of the parts of the fork-versioned-parts
// experiment, so UserMessageContent.tsx, an upstream file, only calls into it.

import type React from "react";
import { ForkChatLink } from "../ChatElements/tools/ForkChatLink";
import {
	type FamilyMessage,
	parseFamilyMessage,
} from "../ChatElements/tools/forkFamilyMessage";
import { useForkExperiment } from "../ChatElements/tools/forkToolUtils";
import {
	type ForkMessageParts,
	getForkAnswerBody,
	getForkInlineCommentMarkdown,
	getForkOriginLabel,
	isForkUserOrigin,
	mayBeForkFamilyMessage,
} from "../ChatElements/tools/forkVersionedParts";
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
	return (
		<span className="block text-xs text-content-secondary">
			{content.label}
		</span>
	);
};

// The payload replaces the first block only when that block is exactly the
// part's text, so the message shows the part once, from the payload or from
// its text.
const renderForkPayload = (
	blocks: readonly UserInlineRenderBlock[],
	parts: ForkMessageParts,
): (UserInlineContent & { label: string | undefined }) | undefined => {
	const [firstBlock, ...restBlocks] = blocks;
	const { payload } = parts;
	if (
		!payload ||
		firstBlock?.type !== "response" ||
		firstBlock.text !== payload.text
	) {
		return undefined;
	}
	if (payload.kind === "question-answer") {
		return {
			isAsyncAnswer: true,
			label: undefined,
			blocks: [
				{ ...firstBlock, text: getForkAnswerBody(payload.answer) },
				...restBlocks,
			],
		};
	}
	return {
		isAsyncAnswer: false,
		label: "Comment on a quote",
		blocks: [
			{ ...firstBlock, text: getForkInlineCommentMarkdown(payload.comment) },
			...restBlocks,
		],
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
		mayBeForkFamilyMessage(parts.origin)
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
