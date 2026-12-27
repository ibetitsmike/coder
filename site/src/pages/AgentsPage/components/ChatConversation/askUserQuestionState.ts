import type * as TypesGen from "#/api/typesGenerated";
import { isAfter } from "#/utils/time";
import {
	getForkMessageOrigin,
	isForkUserOrigin,
} from "../ChatElements/tools/forkVersionedParts";
import { isAsyncAskUserQuestionResult } from "../ChatElements/tools/utils";
import { isPendingRowID } from "./chatStore";
import { withNestedTools } from "./forkNestedTools";
import { getMessageText, parseAsyncAnswerContent } from "./messageParsing";
import type { MergedTool, ParsedMessageEntry } from "./types";

/** Question progress derived from the transcript, the live stream and the queue. */
export type AskUserQuestionState = {
	/** Compare by identity: a provider can reuse an older call's ID. */
	latestTool: MergedTool | undefined;
	/**
	 * Set only by delivered messages, never by queued ones. Also set, without a
	 * response text, when a context boundary closes the question.
	 */
	isLatestAnswered: boolean;
	/** Values keep the prefix line of answers that name their call. */
	responseTextByTool: ReadonlyMap<MergedTool, string>;
	/**
	 * The latest question while it is async and not answered or closed. A
	 * queued answer leaves it open because the queue can drop the answer
	 * before delivery.
	 */
	openAsyncQuestion: MergedTool | undefined;
};

// A call supersedes nothing until its result arrives without an error. A
// persisted call from a failed step has no result, though mergeTools still
// marks it completed once the chat stops.
const isValidAskUserQuestion = (tool: MergedTool): boolean =>
	tool.name === "ask_user_question" &&
	tool.status === "completed" &&
	tool.result !== undefined;

// Fork: a question from the CLI counts once its bash call has a result too,
// which is when the server ends the turn for it.
const getQuestionTools = (tools: readonly MergedTool[]): MergedTool[] =>
	tools.flatMap((tool) =>
		tool.status === "completed" && tool.result !== undefined
			? withNestedTools([tool])
			: [tool],
	);

// Providers can reuse a call ID, so an answer queued before the newest call
// with its ID answers an older call.
const isQueuedBeforeCall = (
	queuedMessage: TypesGen.ChatQueuedMessage,
	callStartedAt: string | undefined,
): boolean =>
	callStartedAt !== undefined &&
	isAfter(callStartedAt, queuedMessage.created_at);

/**
 * A blocking question is answered by the next user message that does not
 * answer another call; an async one only by a message whose first line
 * names its call. As on the server, clearing the context closes both kinds,
 * and a compaction closes only a blocking one, because it can run while the
 * agent works on.
 */
export const deriveAskUserQuestionState = (
	parsedMessages: readonly ParsedMessageEntry[],
	liveTools: readonly MergedTool[],
	queuedMessages: readonly TypesGen.ChatQueuedMessage[],
): AskUserQuestionState => {
	let latestTool: MergedTool | undefined;
	let isLatestAnswered = false;
	let pendingBlockingTool: MergedTool | undefined;
	const responseTextByTool = new Map<MergedTool, string>();
	// Providers can reuse a call ID in a later turn, so an answer belongs to
	// the newest call before it that has its ID.
	const latestToolById = new Map<string, MergedTool>();

	for (const { message, parsed } of parsedMessages) {
		// The calls before a tool message already carry its results.
		if (message.role === "tool") {
			continue;
		}
		for (const tool of getQuestionTools(parsed.tools)) {
			if (!isValidAskUserQuestion(tool)) {
				continue;
			}
			latestTool = tool;
			isLatestAnswered = false;
			latestToolById.set(tool.id, tool);
			pendingBlockingTool = isAsyncAskUserQuestionResult(tool.result)
				? undefined
				: tool;
		}
		for (const tool of parsed.tools) {
			if (
				tool.status === "completed" &&
				(tool.name === "chat_cleared" ||
					(tool.name === "chat_summarized" && pendingBlockingTool))
			) {
				isLatestAnswered = true;
				pendingBlockingTool = undefined;
			}
		}
		if (message.role !== "user") {
			continue;
		}
		// A pending send's optimistic row is not a delivered answer: the send
		// can still fail, and the form must then show its error.
		if (isPendingRowID(message.id)) {
			continue;
		}

		const asyncAnswer = parseAsyncAnswerContent(message.content, {
			afterInlineComments: true,
		});
		if (asyncAnswer) {
			const answeredTool = latestToolById.get(asyncAnswer.toolCallId);
			if (answeredTool) {
				responseTextByTool.set(answeredTool, asyncAnswer.text);
			}
			if (asyncAnswer.toolCallId === latestTool?.id) {
				isLatestAnswered = true;
				pendingBlockingTool = undefined;
			}
		} else if (pendingBlockingTool !== undefined) {
			isLatestAnswered = true;
			// Any visible message ends a blocking question, but only the user's
			// own text is its answer, not text another chat or an integration
			// sent.
			const responseText = isForkUserOrigin(
				getForkMessageOrigin(message.content),
			)
				? getMessageText(message.content)
				: "";
			if (responseText.length > 0) {
				responseTextByTool.set(pendingBlockingTool, responseText);
			}
			pendingBlockingTool = undefined;
		}
	}

	// A question still in the stream is newer than every persisted one.
	const liveQuestion = liveTools.findLast(isValidAskUserQuestion);
	if (liveQuestion) {
		latestTool = liveQuestion;
		isLatestAnswered = false;
		latestToolById.set(liveQuestion.id, liveQuestion);
	}

	const openAsyncQuestion =
		latestTool &&
		isAsyncAskUserQuestionResult(latestTool.result) &&
		!isLatestAnswered
			? latestTool
			: undefined;

	// A queued answer only records its text, so the card shows it and the
	// page hides the dock. openAsyncQuestion is set before this loop, so the
	// dock comes back if the queue drops the answer.
	for (const queuedMessage of queuedMessages) {
		// A pending send's optimistic row is not an answer the server holds.
		// Counting it would mark the question answered before the request
		// settles, so a failed send could not show its error.
		if (isPendingRowID(queuedMessage.id)) {
			continue;
		}
		const asyncAnswer = parseAsyncAnswerContent(queuedMessage.content, {
			afterInlineComments: true,
		});
		const answeredTool =
			asyncAnswer && latestToolById.get(asyncAnswer.toolCallId);
		if (
			asyncAnswer &&
			answeredTool &&
			!responseTextByTool.has(answeredTool) &&
			!isQueuedBeforeCall(queuedMessage, answeredTool.startedAt)
		) {
			responseTextByTool.set(answeredTool, asyncAnswer.text);
		}
	}

	return {
		latestTool,
		isLatestAnswered,
		responseTextByTool,
		openAsyncQuestion,
	};
};
