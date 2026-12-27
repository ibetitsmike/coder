// This file is fork code: it shows in the chat top bar what an idle chat still
// waits for. ChatTopBar.tsx renders it as one element.

import type { Chat, ChatStatus } from "#/api/typesGenerated";
import { Badge } from "#/components/Badge/Badge";
import { useForkActivityStatus } from "./ChatsSidebar/tree/forkActivityStatus";

type ForkActivityBadgeProps = {
	readonly chat: Chat;
	readonly status: ChatStatus;
};

/** It shrinks to its icon before the chat title loses any width. */
export const ForkActivityBadge: React.FC<ForkActivityBadgeProps> = ({
	chat,
	status,
}) => {
	const activity = useForkActivityStatus({ ...chat, status });
	if (!activity) {
		return null;
	}
	const { icon: Icon, label } = activity;
	return (
		<Badge
			size="sm"
			title={label}
			className="min-w-6 shrink-[999] max-sm:shrink-0"
		>
			<Icon className="shrink-0" />
			<span className="truncate max-sm:sr-only">{label}</span>
		</Badge>
	);
};
