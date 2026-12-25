// This file is fork code: the dialog of the fork-chat-recall experiment that
// shows what the index holds of one chat.

import { useInfiniteQuery } from "react-query";
import { chatRecallExcerpts } from "#/api/queries/forkChatRecall";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { Button } from "#/components/Button/Button";
import {
	Dialog,
	DialogClose,
	DialogContent,
	DialogDescription,
	DialogFooter,
	DialogHeader,
	DialogTitle,
} from "#/components/Dialog/Dialog";
import { Loader } from "#/components/Loader/Loader";
import { Spinner } from "#/components/Spinner/Spinner";
import { formatUpdatedAt } from "../../components/SkillsTableView";

type ForkChatRecallExcerptsDialogProps = {
	chatId: string;
	title: string;
	onClose: () => void;
	onCloseAutoFocus: (event: Event) => void;
};

/** Open while mounted, so `onClose` must unmount it. */
export const ForkChatRecallExcerptsDialog: React.FC<
	ForkChatRecallExcerptsDialogProps
> = ({ chatId, title, onClose, onCloseAutoFocus }) => {
	const excerptsQuery = useInfiniteQuery(chatRecallExcerpts(chatId));
	const excerpts = excerptsQuery.data?.pages.flat();

	return (
		<Dialog open onOpenChange={(open) => !open && onClose()}>
			<DialogContent className="max-w-3xl" onCloseAutoFocus={onCloseAutoFocus}>
				<DialogHeader>
					<DialogTitle>{title}</DialogTitle>
					<DialogDescription>
						This is the text that the recall index holds of this chat. Values
						that look like credentials are replaced with [redacted].
					</DialogDescription>
				</DialogHeader>
				{excerptsQuery.isLoading && <Loader label="Loading excerpts" />}
				{excerpts?.length === 0 && (
					<p className="m-0 text-sm text-content-secondary">
						The index holds no excerpts of this chat anymore.
					</p>
				)}
				{excerpts && excerpts.length > 0 && (
					<ol className="m-0 flex list-none flex-col gap-4 p-0">
						{excerpts.map((excerpt) => (
							<li
								key={excerpt.id}
								className="flex flex-col gap-2 rounded-md border p-4"
							>
								<span className="text-xs text-content-secondary">
									{formatUpdatedAt(excerpt.started_at)}
								</span>
								<p className="m-0 whitespace-pre-wrap text-sm wrap-anywhere">
									{excerpt.content}
								</p>
							</li>
						))}
					</ol>
				)}
				{Boolean(excerptsQuery.error) && (
					<ErrorAlert error={excerptsQuery.error} />
				)}
				<DialogFooter>
					{excerptsQuery.hasNextPage && (
						<Button
							variant="outline"
							// A disabled button would lose the focus.
							aria-disabled={excerptsQuery.isFetchingNextPage || undefined}
							onClick={() => {
								if (!excerptsQuery.isFetchingNextPage) {
									void excerptsQuery.fetchNextPage();
								}
							}}
						>
							<Spinner loading={excerptsQuery.isFetchingNextPage} />
							Show more
						</Button>
					)}
					<DialogClose asChild>
						<Button>Close</Button>
					</DialogClose>
				</DialogFooter>
			</DialogContent>
		</Dialog>
	);
};
