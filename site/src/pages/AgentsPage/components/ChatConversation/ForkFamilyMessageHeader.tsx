// This file is fork code: it shows a message that message_family_chat, of the
// fork-family-messages experiment, delivered as one from its sender chat, and
// reads the origin of the parts of the fork-versioned-parts experiment, so
// UserMessageContent.tsx, an upstream file, only calls into it.

import type React from "react";
import { ForkChatLink } from "../ChatElements/tools/ForkChatLink";
import {
	type FamilyMessage,
	parseFamilyMessage,
} from "../ChatElements/tools/forkFamilyMessage";
import { useForkExperiment } from "../ChatElements/tools/forkToolUtils";
import {
	type ForkMessageParts,
	isForkUserOrigin,
	mayBeForkFamilyMessage,
} from "../ChatElements/tools/forkVersionedParts";
import type { UserInlineRenderBlock } from "./messageHelpers";

type ForkFamilyMessageHeaderProps = {
	message: FamilyMessage;
};

/** Names the chat that sent a family message and links to it. */
export const ForkFamilyMessageHeader: React.FC<
	ForkFamilyMessageHeaderProps
> = ({ message }) => (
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
): UserInlineContent & { familyMessage: FamilyMessage | undefined } => {
	const isEnabled = useForkExperiment("fork-family-messages");
	const [firstBlock, ...restBlocks] = blocks;
	const familyMessage =
		isEnabled &&
		firstBlock?.type === "response" &&
		mayBeForkFamilyMessage(parts.origin)
			? parseFamilyMessage(firstBlock.text)
			: undefined;
	if (familyMessage && firstBlock?.type === "response") {
		return {
			familyMessage,
			isAsyncAnswer: false,
			blocks: [{ ...firstBlock, text: familyMessage.body }, ...restBlocks],
		};
	}
	if (!isForkUserOrigin(parts.origin)) {
		return { familyMessage: undefined, isAsyncAnswer: false, blocks };
	}
	return { ...splitAsyncAnswer(blocks), familyMessage: undefined };
};
