// This file is fork code: the fork-chat-scratch experiment's shared workspace
// warning. Upstream's AgentChatInput.tsx renders it once in the composer and
// only forwards values it already has in scope.

import { TriangleAlertIcon, XIcon } from "lucide-react";
import type React from "react";
import { useContext, useState } from "react";
import { useQuery } from "react-query";
import { forkWorkspaceActiveChats } from "#/api/queries/forkChatScratch";
import { Button } from "#/components/Button/Button";
import { Spinner } from "#/components/Spinner/Spinner";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";

/**
 * Remembers "Don't show again" for this warning only. It is not a consent
 * record and nothing else reads it.
 */
export const forkSharedWorkspaceWarningStorageKey =
	"agents.fork-chat-scratch.shared-workspace-warning-dismissed";

const readPermanentlyDismissed = (): boolean => {
	try {
		return (
			localStorage.getItem(forkSharedWorkspaceWarningStorageKey) === "true"
		);
	} catch {
		return false;
	}
};

const writePermanentlyDismissed = () => {
	try {
		localStorage.setItem(forkSharedWorkspaceWarningStorageKey, "true");
	} catch {
		// Without storage the warning still hides for this session.
	}
};

const noticeClassName =
	"flex items-start gap-1.5 border-b border-border/70 px-3 py-1.5 text-xs text-content-warning";

type ForkSharedWorkspaceWarningProps = {
	/** The chat being composed in, or undefined for a new chat. */
	chatId?: string;
	/** The workspace the chat uses or will use. */
	workspaceId?: string | null;
	/**
	 * Marks workspaceId as a target the chat is not attached to yet, such as
	 * a workspace an attachment request proposes. The check then runs on the
	 * first render too.
	 */
	proposed?: boolean;
};

/**
 * Warns when the selected workspace is already in use by another active chat.
 * A new chat warns for any selected workspace. An existing chat skips the
 * workspace it opened with and checks every workspace after its first change,
 * because that is when it attaches. A proposed workspace is always checked.
 * The warning only informs: dismissing it never approves an attachment.
 */
export const ForkSharedWorkspaceWarning: React.FC<
	ForkSharedWorkspaceWarningProps
> = (props) => {
	// Upstream composer tests mock useDashboard without experiments and render
	// without a DashboardProvider; treat that as the experiment being off.
	const experiments = useContext(DashboardContext)?.experiments ?? [];
	if (!experiments.includes("fork-chat-scratch")) {
		return null;
	}
	return <SharedWorkspaceWarning {...props} />;
};

const SharedWorkspaceWarning: React.FC<ForkSharedWorkspaceWarningProps> = ({
	chatId,
	workspaceId,
	proposed = false,
}) => {
	const [baseline, setBaseline] = useState(() => ({
		chatId,
		workspaceId,
		changed: false,
	}));
	const [permanentlyDismissed, setPermanentlyDismissed] = useState(
		readPermanentlyDismissed,
	);
	const [dismissedWorkspaceId, setDismissedWorkspaceId] = useState<
		string | null
	>(null);

	// A different chat starts a new baseline: its current workspace was
	// attached before this composer opened.
	if (baseline.chatId !== chatId) {
		setBaseline({ chatId, workspaceId, changed: false });
	} else if (!baseline.changed && baseline.workspaceId !== workspaceId) {
		setBaseline({ ...baseline, changed: true });
	}

	const isAttaching =
		Boolean(workspaceId) &&
		(proposed ||
			chatId === undefined ||
			(baseline.chatId === chatId &&
				(baseline.changed || baseline.workspaceId !== workspaceId)));
	const shouldCheck =
		isAttaching &&
		!permanentlyDismissed &&
		dismissedWorkspaceId !== workspaceId;

	const activeChatsQuery = useQuery({
		...forkWorkspaceActiveChats(workspaceId ?? "", chatId),
		enabled: shouldCheck,
	});

	if (!shouldCheck) {
		return null;
	}

	const dismissButton = (
		<Button
			type="button"
			variant="subtle"
			size="icon"
			aria-label="Dismiss shared workspace warning"
			className="size-6 shrink-0 rounded text-border-warning hover:text-content-primary"
			onClick={() => setDismissedWorkspaceId(workspaceId ?? null)}
		>
			<XIcon className="size-3.5" />
		</Button>
	);

	// A failed recheck keeps the earlier result cached; the failure still wins.
	if (activeChatsQuery.isError) {
		return (
			<div role="status" className={noticeClassName}>
				<TriangleAlertIcon className="mt-px size-3.5 shrink-0" />
				<span className="flex-1">
					Couldn't check whether another active chat uses this workspace.
				</span>
				<Button
					type="button"
					variant="subtle"
					size="xs"
					className="shrink-0"
					disabled={activeChatsQuery.isFetching}
					onClick={() => void activeChatsQuery.refetch()}
				>
					Retry
				</Button>
				{dismissButton}
			</div>
		);
	}

	// Only the first check for a workspace shows this; a refetch keeps the
	// cached result on screen.
	if (activeChatsQuery.isLoading) {
		return (
			<div
				role="status"
				className="flex items-center gap-1.5 border-b border-border/70 px-3 py-1.5 text-xs text-content-secondary"
			>
				<Spinner loading size="sm" className="shrink-0" />
				<span>Checking whether another active chat uses this workspace.</span>
			</div>
		);
	}

	if (!activeChatsQuery.data?.other_active_chats) {
		return null;
	}

	return (
		<div role="status" className={noticeClassName}>
			<TriangleAlertIcon className="mt-px size-3.5 shrink-0" />
			<span className="flex-1">
				Another active chat uses this workspace. Chats on one workspace share
				its files, processes and ports. Each chat gets its own{" "}
				<code>$TMPDIR</code>, but fixed paths such as{" "}
				<code>/tmp/pr-body.md</code> are still shared. Choose a separate
				workspace for unrelated work.
			</span>
			<Button
				type="button"
				variant="subtle"
				size="xs"
				className="shrink-0"
				onClick={() => {
					writePermanentlyDismissed();
					setPermanentlyDismissed(true);
				}}
			>
				Don't show again
			</Button>
			{dismissButton}
		</div>
	);
};
