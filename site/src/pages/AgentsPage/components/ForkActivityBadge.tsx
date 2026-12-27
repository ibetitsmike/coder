// This file is fork code: it shows in the chat top bar what an idle chat still
// waits for, and which of its subagents are paused. ChatTopBar.tsx renders it
// as one element.

import { cn } from "cn";
import { ClockIcon, PauseIcon } from "lucide-react";
import { Link, useLocation } from "react-router";
import type { Chat, ChatStatus } from "#/api/typesGenerated";
import { Badge } from "#/components/Badge/Badge";
import {
	Popover,
	PopoverContent,
	PopoverTrigger,
} from "#/components/Popover/Popover";
import { getSafetyPausedChats } from "../utils/forkSafetyPause";
import {
	useForkActiveChats,
	useForkActivityStatus,
} from "./ChatsSidebar/tree/forkActivityStatus";
import { getChatDisplayConfig } from "./ChatsSidebar/tree/statusConfig";

/** An active idle chat without a count of its own waits for a pull request. */
const eventStatus = {
	icon: ClockIcon,
	className: "text-content-secondary",
	label: "Waiting for an event",
};

const ActiveChatLink: React.FC<{ readonly chat: Chat }> = ({ chat }) => {
	const location = useLocation();
	const waiting = useForkActivityStatus(chat);
	const {
		icon: Icon,
		className,
		label,
	} = waiting ??
	(chat.status === "waiting" ? eventStatus : getChatDisplayConfig(chat));
	return (
		<Link
			to={{ pathname: `/agents/${chat.id}`, search: location.search }}
			className="flex items-start gap-2 rounded-sm px-2 py-1.5 text-content-primary no-underline hover:bg-surface-secondary focus-visible:outline-hidden focus-visible:ring-2 focus-visible:ring-content-link"
		>
			<Icon aria-hidden className={cn("mt-0.5 size-3.5 shrink-0", className)} />
			<span className="flex min-w-0 flex-col">
				<span className="truncate text-sm">{chat.title}</span>{" "}
				<span className="text-xs text-content-secondary">{label}</span>
			</span>
		</Link>
	);
};

type ForkActivityBadgeProps = {
	readonly chat: Chat;
	readonly status: ChatStatus;
	/** The chats below chat that the badge can link to. */
	readonly descendants: readonly Chat[];
};

/**
 * It shrinks to its icon before the chat title loses any width. It opens a list
 * of the paused and the active descendants, if there are any.
 */
export const ForkActivityBadge: React.FC<ForkActivityBadgeProps> = ({
	chat,
	status,
	descendants,
}) => {
	const activity = useForkActivityStatus({ ...chat, status });
	const pausedChats = getSafetyPausedChats(descendants);
	const activeChats = useForkActiveChats(descendants);
	const paused = pausedChats.length > 0 && {
		icon: PauseIcon,
		className: "text-content-warning",
		label: [
			pausedChats.length === 1
				? "1 subagent is paused"
				: `${pausedChats.length} subagents are paused`,
			activity?.label,
		]
			.filter(Boolean)
			.join(". "),
	};
	const shown = paused || activity;
	if (!shown) {
		return null;
	}
	const { icon: Icon, className, label } = shown;
	// A paused chat can still have active chats below it.
	const listedChats = [...new Set([...pausedChats, ...activeChats])];
	const badgeClassName = "min-w-6 shrink-[999] max-sm:shrink-0";
	const content = (
		<>
			<Icon className={cn("shrink-0", className)} />
			<span className="truncate max-sm:sr-only">{label}</span>
		</>
	);
	if (listedChats.length === 0) {
		return (
			<Badge size="sm" title={label} className={badgeClassName}>
				{content}
			</Badge>
		);
	}
	return (
		// The key closes the list when a link opens another chat.
		<Popover key={chat.id}>
			<Badge asChild hover size="sm" className={badgeClassName}>
				<PopoverTrigger title={label} aria-label={`${label}. Show agents`}>
					{content}
				</PopoverTrigger>
			</Badge>
			<PopoverContent align="start" aria-label="Agents" className="p-1">
				<ul className="m-0 list-none p-0">
					{listedChats.map((listedChat) => (
						<li key={listedChat.id}>
							<ActiveChatLink chat={listedChat} />
						</li>
					))}
				</ul>
			</PopoverContent>
		</Popover>
	);
};
