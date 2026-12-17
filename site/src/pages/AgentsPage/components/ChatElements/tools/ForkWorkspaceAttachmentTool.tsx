// This file is fork code: it renders the request_workspace_attachment tool of
// the fork-workspace-reuse experiment, where the chat owner approves or
// declines attaching an existing workspace.

import type React from "react";
import { useMutation, useQuery, useQueryClient } from "react-query";
import { useParams } from "react-router";
import { getErrorDetail, getErrorMessage } from "#/api/errors";
import { chat } from "#/api/queries/chats";
import {
	chatWorkspaceAttachments,
	decideChatWorkspaceAttachmentMutation,
} from "#/api/queries/forkWorkspaceReuse";
import type {
	ForkChatWorkspaceAttachmentRequest,
	ForkChatWorkspaceAttachmentStatus,
} from "#/api/typesGenerated";
import { ForkChatWorkspaceAttachmentStatuses } from "#/api/typesGenerated";
import { Button } from "#/components/Button/Button";
import { useAuthenticated } from "#/hooks/useAuthenticated";
import { ForkSharedWorkspaceWarning } from "../../ForkSharedWorkspaceWarning";
import { useCanWriteChat } from "../../ForkWorkflows/useCanWriteChat";
import type { ForkToolRendererProps } from "./forkToolRenderers";
import { forkToolErrorMessage } from "./forkToolUtils";
import { ToolCall } from "./ToolCall";
import { asString, parseArgs } from "./utils";

const failedLabel = "Failed to request a workspace";

type AttachmentTarget = {
	status: ForkChatWorkspaceAttachmentStatus;
	workspaceId: string;
	workspace: string;
	templateName: string;
	confirmationRequired: boolean;
	/** The latest build status when the call read it. Absent on a replay. */
	buildStatus: string;
};

const isAttachmentStatus = (
	value: unknown,
): value is ForkChatWorkspaceAttachmentStatus =>
	ForkChatWorkspaceAttachmentStatuses.some((status) => status === value);

const parseResult = (result: unknown): AttachmentTarget | null => {
	const record = parseArgs(result);
	const workspace = parseArgs(record?.workspace);
	const id = asString(workspace?.id);
	if (!record || !workspace || !isAttachmentStatus(record.status) || !id) {
		return null;
	}
	return {
		status: record.status,
		workspaceId: id,
		workspace: `${asString(workspace.owner_username)}/${asString(workspace.name)}`,
		templateName: asString(workspace.template_name),
		confirmationRequired: record.confirmation_required === true,
		buildStatus: asString(workspace.status),
	};
};

const fromRow = (
	row: ForkChatWorkspaceAttachmentRequest,
	buildStatus: string,
): AttachmentTarget => ({
	status: row.status,
	workspaceId: row.workspace_id,
	workspace: `${row.workspace_owner_username}/${row.workspace_name}`,
	templateName: row.template_name,
	confirmationRequired: row.confirmation_required,
	buildStatus,
});

const statusLabels: Record<ForkChatWorkspaceAttachmentStatus, string> = {
	pending: "Asks to use a workspace",
	attached: "Attached a workspace",
	denied: "Declined a workspace",
	refused: "Could not attach a workspace",
	superseded: "Replaced a workspace request",
};

const statusNotes: Record<ForkChatWorkspaceAttachmentStatus, string> = {
	pending: "The chat waits for your answer before it uses this workspace.",
	attached: "The chat now uses this workspace.",
	denied: "The chat keeps its current workspace.",
	refused:
		"The workspace was no longer available to this chat, so the chat keeps its current workspace.",
	superseded: "A later request replaced this one.",
};

/** The request comes from the result; the chat's stored request wins. */
export const ForkWorkspaceAttachmentToolRenderer: React.FC<
	ForkToolRendererProps
> = ({ fallback: Fallback, ...props }) => {
	const { agentId } = useParams();
	const { status, isError } = props;
	if (status === "running" || isError) {
		const errorMessage = isError ? forkToolErrorMessage(props.result) : "";
		return (
			<ToolCall.Root
				className="w-full"
				status={status}
				isError={isError}
				errorMessage={errorMessage || failedLabel}
				hasContent={errorMessage.trim() !== ""}
			>
				<ToolCall.Header
					iconName="fork_workspace_attachment"
					label={isError ? failedLabel : "Requesting a workspace…"}
				/>
				<ToolCall.Content>
					<ToolCall.ErrorDetail>{errorMessage.trim()}</ToolCall.ErrorDetail>
				</ToolCall.Content>
			</ToolCall.Root>
		);
	}
	const target = parseResult(props.result);
	if (!target || !agentId || !props.toolCallId) {
		return <Fallback {...props} />;
	}
	return (
		<WorkspaceAttachmentCard
			chatId={agentId}
			toolCallId={props.toolCallId}
			status={status}
			resultTarget={target}
		/>
	);
};

type WorkspaceAttachmentCardProps = {
	chatId: string;
	toolCallId: string;
	status: ForkToolRendererProps["status"];
	resultTarget: AttachmentTarget;
};

const WorkspaceAttachmentCard: React.FC<WorkspaceAttachmentCardProps> = ({
	chatId,
	toolCallId,
	status,
	resultTarget,
}) => {
	const queryClient = useQueryClient();
	const userId = useAuthenticated().user.id;
	const requestsQuery = useQuery(chatWorkspaceAttachments(chatId));
	const chatQuery = useQuery(chat(chatId));
	const canWriteChat = useCanWriteChat(chatQuery.data);
	const decideMutation = useMutation(
		decideChatWorkspaceAttachmentMutation(queryClient, chatId),
	);

	const row = requestsQuery.data?.find((r) => r.tool_call_id === toolCallId);
	// The result is a snapshot from the call; only the stored request says
	// whether it is still waiting, so only a stored request is answerable.
	const target = row ? fromRow(row, resultTarget.buildStatus) : resultTarget;
	const pending = row?.status === "pending" && row.confirmation_required;
	const isOwner =
		chatQuery.data !== undefined && chatQuery.data.owner_id === userId;
	const chatIdle =
		chatQuery.data?.status === "waiting" || chatQuery.data?.status === "error";
	const canAnswer =
		pending && isOwner && canWriteChat === true && !decideMutation.isPending;

	const answer = (approve: boolean) => {
		if (!row) {
			return;
		}
		decideMutation.mutate({
			tool_call_id: toolCallId,
			workspace_id: row.workspace_id,
			approve,
		});
	};

	let note = statusNotes[target.status];
	if (pending && chatQuery.data && !isOwner) {
		note = "Only the chat owner can answer this request.";
	} else if (pending && chatQuery.data && !chatIdle) {
		note = "The chat is busy. Answer when it stops.";
	}
	const errorDetail = decideMutation.isError
		? getErrorDetail(decideMutation.error)
		: undefined;

	return (
		<ToolCall.Root
			className="w-full"
			status={status}
			hasContent
			defaultExpanded={resultTarget.status === "pending"}
		>
			<ToolCall.Header
				iconName="fork_workspace_attachment"
				label={statusLabels[target.status]}
			/>
			<ToolCall.Content>
				<div className="mt-1.5 flex flex-col gap-2 text-xs">
					<dl className="m-0 flex flex-col gap-0.5 text-content-secondary">
						<div className="flex gap-1.5">
							<dt>Workspace:</dt>
							<dd className="m-0 min-w-0 break-words font-medium text-content-primary">
								{target.workspace}
							</dd>
						</div>
						{target.templateName !== "" && (
							<div className="flex gap-1.5">
								<dt>Template:</dt>
								<dd className="m-0 min-w-0 break-words text-content-primary">
									{target.templateName}
								</dd>
							</div>
						)}
						{target.buildStatus !== "" && (
							<div className="flex gap-1.5">
								<dt>Status:</dt>
								<dd className="m-0 text-content-primary">
									{target.buildStatus}
								</dd>
							</div>
						)}
						<div className="flex gap-1.5">
							<dt>ID:</dt>
							<dd className="m-0 min-w-0 break-all font-mono text-content-primary">
								{target.workspaceId}
							</dd>
						</div>
					</dl>
					<p className="m-0 text-content-secondary">{note}</p>
					{pending && (
						<ForkSharedWorkspaceWarning
							chatId={chatId}
							workspaceId={row.workspace_id}
							proposed
						/>
					)}
					{pending && isOwner && canWriteChat === true && (
						<div className="flex gap-2">
							<Button
								size="sm"
								disabled={!canAnswer || !chatIdle}
								onClick={() => answer(true)}
							>
								Attach {target.workspace}
							</Button>
							<Button
								size="sm"
								variant="outline"
								disabled={!canAnswer || !chatIdle}
								onClick={() => answer(false)}
							>
								Decline
							</Button>
						</div>
					)}
					{decideMutation.isError && (
						<div role="alert" className="text-content-destructive">
							{getErrorMessage(
								decideMutation.error,
								"Failed to answer the request.",
							)}
							{errorDetail && <div>{errorDetail}</div>}
						</div>
					)}
					{requestsQuery.isError && !row && (
						<p className="m-0 text-content-secondary">
							Couldn't load the current state of this request.
						</p>
					)}
				</div>
			</ToolCall.Content>
		</ToolCall.Root>
	);
};
