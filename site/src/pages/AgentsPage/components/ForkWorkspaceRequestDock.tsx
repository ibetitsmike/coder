// This file is fork code: the fork-workspace-reuse experiment's card for a
// chat that asks to use an existing workspace. Upstream's ChatPageContent.tsx
// renders it once, next to the question docks.

import { cn } from "cn";
import { MonitorIcon } from "lucide-react";
import type React from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import { getErrorMessage } from "#/api/errors";
import {
	answerWorkspaceRequest,
	chatWorkspaceRequest,
	chatWorkspaceRequestKey,
} from "#/api/queries/forkWorkspaceRequest";
import type { Chat, ChatStatus } from "#/api/typesGenerated";
import { Alert, AlertDescription, AlertTitle } from "#/components/Alert/Alert";
import { Button } from "#/components/Button/Button";
import { Spinner } from "#/components/Spinner/Spinner";
import { useDashboard } from "#/modules/dashboard/useDashboard";
import { chatWidthClass, useChatFullWidth } from "../hooks/useChatFullWidth";
import { ForkSharedWorkspaceWarning } from "./ForkSharedWorkspaceWarning";

type DockProps = {
	chat: Pick<Chat, "id" | "parent_chat_id">;
	chatStatus: ChatStatus | null;
	/** The viewer cannot act on this chat: it is archived, or another user's. */
	isReadOnly: boolean;
	/** The page accepts a turn now, so the request takes an answer. */
	canAnswer: boolean;
};

export const ForkWorkspaceRequestDock: React.FC<DockProps> = ({
	chat,
	chatStatus,
	isReadOnly,
	canAnswer,
}) => {
	const { experiments } = useDashboard();
	if (
		!experiments.includes("fork-workspace-reuse") ||
		chat.parent_chat_id ||
		isReadOnly ||
		chatStatus !== "waiting"
	) {
		return null;
	}
	return <WorkspaceRequestCard chatId={chat.id} canAnswer={canAnswer} />;
};

type CardProps = { chatId: string; canAnswer: boolean };

const WorkspaceRequestCard: React.FC<CardProps> = ({ chatId, canAnswer }) => {
	const [chatFullWidth] = useChatFullWidth();
	const queryClient = useQueryClient();
	const { data: request, ...query } = useQuery(chatWorkspaceRequest(chatId));
	// The mutation stays pending until the request is loaded again.
	const mutation = useMutation(answerWorkspaceRequest(queryClient, chatId));
	const className = cn("mx-auto mb-2 w-full", chatWidthClass(chatFullWidth));

	// A failed refresh keeps the loaded request, which may be stale by then.
	const loadError = query.isError && (
		<Alert
			className={className}
			severity="error"
			actions={
				<Button
					size="sm"
					variant="subtle"
					disabled={query.isFetching}
					onClick={() => void query.refetch()}
				>
					Retry
				</Button>
			}
		>
			<AlertTitle>
				{request
					? "Couldn't refresh this request"
					: "Couldn't check whether the agent asks for a workspace"}
			</AlertTitle>
			<AlertDescription>
				{getErrorMessage(query.error, "Something went wrong.")}
			</AlertDescription>
		</Alert>
	);
	if (!request) {
		return loadError ? <div className="px-4">{loadError}</div> : null;
	}

	const { tool_call_id, workspace } = request;
	const answer = (approve: boolean) => {
		// A second click can come before the buttons render as disabled.
		const mutationKey = chatWorkspaceRequestKey(chatId);
		if (queryClient.isMutating({ mutationKey }) === 0) {
			mutation.mutate({ tool_call_id, approve });
		}
	};
	const answerButton = (approve: boolean) => (
		<Button
			size="sm"
			variant={approve ? "default" : "outline"}
			disabled={!canAnswer || mutation.isPending}
			onClick={() => answer(approve)}
		>
			<Spinner
				loading={mutation.isPending && mutation.variables.approve === approve}
			/>
			{approve ? "Approve" : "Decline"}
		</Button>
	);

	return (
		<div className="px-4">
			{loadError}
			<section
				aria-label="Workspace request"
				className={cn(
					className,
					"rounded-lg border border-solid border-border bg-surface-primary text-xs text-content-secondary shadow-sm",
				)}
			>
				{/* Only a chat without a workspace asks, so it warns like a new chat. */}
				<ForkSharedWorkspaceWarning workspaceId={workspace.id} />
				<div className="flex flex-col gap-2 px-3 py-2.5">
					<div className="flex items-center gap-1.5">
						<MonitorIcon aria-hidden="true" className="size-3.5 shrink-0" />
						The agent asks to use an existing workspace for this chat
					</div>
					<div className="break-words text-sm font-medium text-content-primary">
						{workspace.owner}/{workspace.name}
					</div>
					<div>
						Template {workspace.template}, {workspace.status}
					</div>
					{workspace.shared && (
						<div>
							This workspace belongs to {workspace.owner}. Its owner can read
							what this chat does there.
						</div>
					)}
					{/* A refresh can replace the request that this error is about. */}
					{mutation.isError &&
						mutation.variables.tool_call_id === tool_call_id && (
							<Alert severity="error">
								<AlertTitle>
									{getErrorMessage(
										mutation.error,
										"Failed to send the answer.",
									)}
								</AlertTitle>
							</Alert>
						)}
					<div className="flex flex-wrap items-center gap-2">
						{answerButton(true)}
						{answerButton(false)}
						{!canAnswer &&
							"You can answer once the chat is ready for a message."}
					</div>
				</div>
			</section>
		</div>
	);
};
