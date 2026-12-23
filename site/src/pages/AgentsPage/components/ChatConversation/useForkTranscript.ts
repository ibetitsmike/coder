import { forkAttachNestedTools } from "./forkNestedTools";
import {
	getPendingToolCallIDs,
	parseMessagesWithMergedTools,
} from "./messageParsing";
import type { ParsedMessageEntry, StreamState } from "./types";
import {
	type UseForkNestedCallsOptions,
	useForkNestedCalls,
} from "./useForkNestedCalls";

type UseForkTranscriptOptions = UseForkNestedCallsOptions & {
	liveToolResults: StreamState["toolResults"] | undefined;
};

// A hook of its own, so the compiler caches the parse. In the page a hook runs
// between the parse and its last use, which stops the cache, and each streamed
// token would parse every message and render it again.
const useParsedMessages = ({
	messages,
	chatStatus,
	liveToolResults,
}: UseForkTranscriptOptions): ParsedMessageEntry[] => {
	"use memo";
	return parseMessagesWithMergedTools(messages, {
		pendingToolCallIDs: getPendingToolCallIDs(messages, chatStatus),
		liveToolResults,
	});
};

/** Parses the messages and puts the nested calls on their bash calls. */
export const useForkTranscript = (options: UseForkTranscriptOptions) => {
	const entries = useParsedMessages(options);
	const { nestedTools, isWatchPaused, ...nestedCalls } =
		useForkNestedCalls(options);
	return {
		...nestedCalls,
		parsedMessages: forkAttachNestedTools(
			entries,
			nestedTools,
			options.chatStatus,
			isWatchPaused,
		),
	};
};
