import { cn } from "cn";
import { Alert, AlertDescription } from "#/components/Alert/Alert";
import { RetryButton } from "#/components/RetryButton/RetryButton";
import { chatWidthClass, useChatFullWidth } from "../hooks/useChatFullWidth";

type ForkNestedCallsAlertProps = {
	isRetrying: boolean;
	onRetry: () => void;
};

/** Warns above the composer that the calls of bash commands did not load. */
export const ForkNestedCallsAlert: React.FC<ForkNestedCallsAlertProps> = ({
	isRetrying,
	onRetry,
}) => {
	const [chatFullWidth] = useChatFullWidth();
	return (
		<div className="shrink-0 overflow-y-auto px-4 pb-2 scrollbar-gutter-stable scrollbar-thin">
			<Alert
				severity="warning"
				className={cn("mx-auto w-full", chatWidthClass(chatFullWidth))}
				actions={
					<RetryButton
						variant="outline"
						size="sm"
						isRetrying={isRetrying}
						onRetry={onRetry}
					/>
				}
			>
				<AlertDescription>
					Tool activity failed to load. A question or a plan may be missing.
				</AlertDescription>
			</Alert>
		</div>
	);
};
