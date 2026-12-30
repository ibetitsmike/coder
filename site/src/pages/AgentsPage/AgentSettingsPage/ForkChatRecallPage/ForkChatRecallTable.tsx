// This file is fork code: the table of the fork-chat-recall experiment's
// settings page.

import { useRef, useState } from "react";
import { useMutation, useQueryClient } from "react-query";
import { Link as RouterLink } from "react-router";
import { getErrorMessage } from "#/api/errors";
import {
	paginatedChatRecallChats,
	updateChatRecallChat,
} from "#/api/queries/forkChatRecall";
import type { ForkChatRecallChat } from "#/api/typesGenerated";
import { Alert, AlertDescription } from "#/components/Alert/Alert";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { Badge } from "#/components/Badge/Badge";
import { Button } from "#/components/Button/Button";
import { ConfirmDialog } from "#/components/Dialog/ConfirmDialog/ConfirmDialog";
import { PaginationContainer } from "#/components/PaginationWidget/PaginationContainer";
import { RetryButton } from "#/components/RetryButton/RetryButton";
import {
	Table,
	TableBody,
	TableCell,
	TableHead,
	TableHeader,
	TableRow,
} from "#/components/Table/Table";
import { TableEmpty } from "#/components/TableEmpty/TableEmpty";
import { TableLoader } from "#/components/TableLoader/TableLoader";
import { toast } from "#/components/Toaster/toast";
import { usePaginatedQuery } from "#/hooks/usePaginatedQuery";
import { formatUpdatedAt } from "../../components/SkillsTableView";
import { useDialogFocusReturn } from "../../components/useDialogFocusReturn";
import { ForkChatRecallExcerptsDialog } from "./ForkChatRecallExcerptsDialog";

type ForkChatRecallTableProps = {
	organizationId: string;
};

type OpenDialog = {
	type: "excerpts" | "remove";
	chat: ForkChatRecallChat;
};

/** Lists the user's indexed chats, and those they removed to add them back. */
export const ForkChatRecallTable: React.FC<ForkChatRecallTableProps> = ({
	organizationId,
}) => {
	const queryClient = useQueryClient();
	const chatsQuery = usePaginatedQuery(
		paginatedChatRecallChats(organizationId),
	);
	const updateMutation = useMutation(updateChatRecallChat(queryClient));
	const [dialog, setDialog] = useState<OpenDialog>();
	const { rememberTrigger, restoreFocus } = useDialogFocusReturn();
	const tableRef = useRef<HTMLTableElement>(null);

	const addBack = (chat: ForkChatRecallChat) =>
		updateMutation.mutate(
			{ chatId: chat.chat_id, removed: false },
			{
				onSuccess: () => {
					toast.success(
						chatsQuery.data?.enabled
							? `Added "${chatTitle(chat)}" back. It is listed again once it is indexed.`
							: `Added "${chatTitle(chat)}" back. It is indexed when an administrator turns chat recall on.`,
					);
					// The row leaves the list, and takes a focused button with it.
					if (document.activeElement === document.body) {
						tableRef.current?.focus();
					}
				},
				onError: (error) => {
					toast.error(getErrorMessage(error, "Failed to add the chat back."));
				},
			},
		);
	const remove = (chat: ForkChatRecallChat) =>
		updateMutation.mutate(
			{ chatId: chat.chat_id, removed: true },
			{
				onSuccess: () => setDialog(undefined),
				onError: (error) => {
					toast.error(getErrorMessage(error, "Failed to remove the chat."));
				},
			},
		);

	if (chatsQuery.isLoadingError) {
		return (
			<ErrorAlert
				error={chatsQuery.error}
				actions={
					<RetryButton
						size="sm"
						variant="outline"
						isRetrying={chatsQuery.isFetching}
						onRetry={() => void chatsQuery.refetch()}
					/>
				}
			/>
		);
	}

	let tableBody: React.ReactNode;
	const isPastLastPage =
		chatsQuery.currentPage > 1 && chatsQuery.data?.chats.length === 0;
	if (!chatsQuery.data || isPastLastPage) {
		// usePaginatedQuery moves on to a page that has chats.
		tableBody = <TableLoader />;
	} else if (chatsQuery.data.chats.length === 0) {
		tableBody = chatsQuery.data.enabled ? (
			<TableEmpty
				message="No chats are indexed yet"
				description="The server indexes your chats in the background, the most recently used first."
			/>
		) : (
			<TableEmpty
				message="Chat recall is off in this organization"
				description="An administrator can turn it on in the AI settings, under Coder Agents."
			/>
		);
	} else {
		tableBody = chatsQuery.data.chats.map((chat) => (
			<ChatRow
				key={chat.chat_id}
				chat={chat}
				isUpdating={updateMutation.isPending}
				onShowExcerpts={(event) => {
					rememberTrigger(event);
					setDialog({ type: "excerpts", chat });
				}}
				onRemove={(event) => {
					rememberTrigger(event);
					setDialog({ type: "remove", chat });
				}}
				onAddBack={() => addBack(chat)}
			/>
		));
	}

	return (
		<>
			{Boolean(chatsQuery.error) && <ErrorAlert error={chatsQuery.error} />}
			{chatsQuery.data?.enabled === false &&
				chatsQuery.data.chats.length > 0 && (
					<Alert severity="info">
						<AlertDescription>
							Chat recall is off in this organization. The chats that you
							removed stay out if an administrator turns it on again.
						</AlertDescription>
					</Alert>
				)}
			<PaginationContainer
				query={chatsQuery}
				paginationUnitLabel={{ singular: "chat", plural: "chats" }}
			>
				<Table
					ref={tableRef}
					tabIndex={-1}
					aria-label="Indexed and removed chats"
					className="outline-hidden"
				>
					<TableHeader>
						<TableRow>
							<TableHead className="w-full">Chat</TableHead>
							<TableHead>Excerpts</TableHead>
							<TableHead>Actions</TableHead>
						</TableRow>
					</TableHeader>
					<TableBody size="lg">{tableBody}</TableBody>
				</Table>
			</PaginationContainer>
			{dialog?.type === "excerpts" && (
				<ForkChatRecallExcerptsDialog
					chatId={dialog.chat.chat_id}
					title={chatTitle(dialog.chat)}
					onClose={() => setDialog(undefined)}
					onCloseAutoFocus={restoreFocus}
				/>
			)}
			{dialog?.type === "remove" && (
				<ConfirmDialog
					type="delete"
					open
					title="Remove this chat from recall?"
					description={
						<>
							This deletes the excerpts of{" "}
							<strong>{chatTitle(dialog.chat)}</strong>, and new chats no longer
							find it. The chat itself stays, and you can add it back later.
						</>
					}
					confirmText="Remove"
					confirmLoading={updateMutation.isPending}
					onConfirm={() => remove(dialog.chat)}
					onClose={() => {
						if (!updateMutation.isPending) {
							setDialog(undefined);
						}
					}}
					onCloseAutoFocus={restoreFocus}
				/>
			)}
		</>
	);
};

type ChatRowProps = {
	chat: ForkChatRecallChat;
	isUpdating: boolean;
	onShowExcerpts: React.MouseEventHandler<HTMLButtonElement>;
	onRemove: React.MouseEventHandler<HTMLButtonElement>;
	onAddBack: () => void;
};

const ChatRow: React.FC<ChatRowProps> = ({
	chat,
	isUpdating,
	onShowExcerpts,
	onRemove,
	onAddBack,
}) => (
	<TableRow>
		<TableCell>
			<RouterLink
				to={`/agents/${chat.chat_id}`}
				className="text-content-primary no-underline hover:underline"
			>
				{chatTitle(chat)}
			</RouterLink>
			<div>Last used {formatUpdatedAt(chat.updated_at)}</div>
		</TableCell>
		<TableCell>
			{chat.removed ? (
				<Badge size="sm">Removed</Badge>
			) : (
				<Button
					size="sm"
					variant="outline"
					aria-label={`${excerptCountLabel(chat)} of ${chatTitle(chat)}`}
					onClick={onShowExcerpts}
				>
					{excerptCountLabel(chat)}
				</Button>
			)}
		</TableCell>
		<TableCell>
			{chat.removed ? (
				<Button
					size="sm"
					variant="outline"
					aria-label={`Add back ${chatTitle(chat)}`}
					// A disabled button would lose the focus.
					aria-disabled={isUpdating || undefined}
					onClick={() => {
						if (!isUpdating) {
							onAddBack();
						}
					}}
				>
					Add back
				</Button>
			) : (
				<Button
					size="sm"
					variant="outline"
					aria-label={`Remove ${chatTitle(chat)}`}
					onClick={onRemove}
				>
					Remove
				</Button>
			)}
		</TableCell>
	</TableRow>
);

const chatTitle = (chat: ForkChatRecallChat) => chat.title || "Untitled";

const excerptCountLabel = (chat: ForkChatRecallChat) =>
	`${chat.excerpt_count.toLocaleString("en-US")} ${
		chat.excerpt_count === 1 ? "excerpt" : "excerpts"
	}`;
