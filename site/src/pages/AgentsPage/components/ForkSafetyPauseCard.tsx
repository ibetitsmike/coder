// This file is fork code: it shows a chat that the runaway guard paused, and
// lets the owner continue it. ChatPageContent.tsx renders it as one element.

import { useState } from "react";
import { useQueryClient } from "react-query";
import { getErrorMessage } from "#/api/errors";
import { chat as chatQuery } from "#/api/queries/chats";
import type {
	Chat,
	ChatQueuedMessage,
	ChatStatus,
} from "#/api/typesGenerated";
import { Alert, AlertDescription, AlertTitle } from "#/components/Alert/Alert";
import { Button } from "#/components/Button/Button";
import { Spinner } from "#/components/Spinner/Spinner";
import { toast } from "#/components/Toaster/toast";
import { formatDateTime } from "#/utils/time";
import { MessageScroller } from "#/vendor/message-scroller";
import { getSafetyPause, isSafetyPaused } from "../utils/forkSafetyPause";
import type { LiveStatusModel } from "./ChatConversation/liveStatusModel";

/** The server ends the reason with it for clients without this card. */
const advice = " Send a message to say how to go on.";

type ForkSafetyPauseCardProps = {
	readonly message: string;
	/** The tool that the agent repeated. Older pauses have none. */
	readonly detail?: string;
	readonly pausedAt?: string;
	/** Who can continue the chat. Nobody can continue an archived chat or a workflow step. */
	readonly continuedBy: "viewer" | "owner" | "nobody";
	/** Messages of other agents wait for the user. */
	readonly hasWaitingMessages: boolean;
	readonly isSending: boolean;
	/** Without it the button is disabled. */
	readonly onContinue?: () => void;
};

/** Says why the chat is paused, and who can continue it. */
export const ForkSafetyPauseCard: React.FC<ForkSafetyPauseCardProps> = ({
	message,
	detail,
	pausedAt,
	continuedBy,
	hasWaitingMessages,
	isSending,
	onContinue,
}) => (
	<Alert
		severity="warning"
		actions={
			continuedBy === "viewer" && (
				<Button
					size="sm"
					variant="outline"
					disabled={isSending || !onContinue}
					onClick={onContinue}
				>
					<Spinner loading={isSending} />
					Continue
				</Button>
			)
		}
	>
		<AlertTitle>{message.replace(advice, "")}</AlertTitle>
		<AlertDescription>
			{(detail || pausedAt) && (
				<span className="block text-content-secondary wrap-anywhere">
					{[detail, pausedAt && formatDateTime(pausedAt)]
						.filter(Boolean)
						.join(" · ")}
				</span>
			)}
			{continuedBy === "viewer" && (
				<span className="block">
					Send a message to say how to go on, or let the agent continue.
					{hasWaitingMessages && " Waiting messages go out with it."}
				</span>
			)}
			{continuedBy === "owner" && (
				<span className="block">Only the owner of the chat can continue it.</span>
			)}
		</AlertDescription>
	</Alert>
);

type ForkSafetyPauseRowProps = {
	readonly chat: Pick<Chat, "id" | "parent_chat_id"> &
		Partial<Pick<Chat, "archived" | "labels" | "last_error">>;
	readonly chatStatus: ChatStatus | null;
	readonly liveStatus: LiveStatusModel;
	readonly pausedAt?: string;
	readonly queuedMessages: readonly ChatQueuedMessage[];
	readonly isReadOnly: boolean;
	/** Sends a message without the draft in the composer. */
	readonly onSend?: (message: string) => Promise<void> | void;
};

/** The transcript row of a paused chat. Other chats get no row. */
export const ForkSafetyPauseRow: React.FC<ForkSafetyPauseRowProps> = ({
	chat,
	chatStatus,
	liveStatus,
	pausedAt,
	queuedMessages,
	isReadOnly,
	onSend,
}) => {
	const queryClient = useQueryClient();
	const [isSending, setIsSending] = useState(false);
	const pause = getSafetyPause(liveStatus, chatStatus, chat.last_error);
	if (!pause) {
		return null;
	}

	const handleContinue = async (send: (message: string) => unknown) => {
		setIsSending(true);
		try {
			// Somebody can have continued the chat since the page heard of it, and
			// a second message would go into the running turn.
			const current = await queryClient.fetchQuery({
				...chatQuery(chat.id),
				staleTime: 0,
			});
			if (isSafetyPaused(current)) {
				// The page shows the error of a failed send.
				await Promise.resolve(send("Continue.")).catch(() => undefined);
			}
		} catch (error) {
			toast.error(getErrorMessage(error, "Failed to continue the chat."));
		} finally {
			setIsSending(false);
		}
	};
	const isWorkflowStep =
		chat.parent_chat_id !== undefined &&
		Boolean(chat.labels?.coder_workflow_run);

	return (
		<MessageScroller.Item messageId="safety-pause">
			<ForkSafetyPauseCard
				message={pause.message}
				detail={pause.detail}
				pausedAt={pausedAt}
				continuedBy={
					chat.archived || isWorkflowStep
						? "nobody"
						: isReadOnly
							? "owner"
							: "viewer"
				}
				hasWaitingMessages={queuedMessages.some(
					(message) => message.busy_behavior === "steer",
				)}
				isSending={isSending}
				onContinue={onSend && (() => void handleContinue(onSend))}
			/>
		</MessageScroller.Item>
	);
};
