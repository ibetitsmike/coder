// This file is fork code: it labels an idle chat with what it still waits for.

import { ClockIcon, MessageCircleQuestionIcon } from "lucide-react";
import { useQuery } from "react-query";
import { forkChatActivity } from "#/api/queries/forkChatActivity";
import type { Chat } from "#/api/typesGenerated";

/**
 * Returns the icon and label of what an idle chat waits for, or undefined when
 * the chat waits for nothing, is not idle or is archived.
 */
export const useForkActivityStatus = (chat: Chat) => {
	const { data } = useQuery(forkChatActivity(chat.id));
	const activity = data ?? chat.fork_activity;
	if (!activity || chat.status !== "waiting" || chat.archived) {
		return undefined;
	}
	// The user's part comes first, so that a narrow row does not cut it off.
	const answers =
		activity.unanswered_questions + Number(activity.waits_for_answer);
	const parts = (
		[
			[answers, "your answer", "answers from you"],
			[activity.active_subagents, "1 subagent", "subagents"],
			[activity.background_commands, "1 command", "commands"],
		] as const
	).flatMap(([n, one, many]) =>
		n > 1 ? [`${n} ${many}`] : n > 0 ? [one] : [],
	);
	if (parts.length === 0) {
		return undefined;
	}
	return {
		icon: answers > 0 ? MessageCircleQuestionIcon : ClockIcon,
		className: "text-content-secondary",
		label: `Waiting for ${new Intl.ListFormat("en-US").format(parts)}`,
	};
};
