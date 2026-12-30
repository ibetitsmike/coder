import { cn } from "cn";
import { useState } from "react";
import { getErrorDetail, getErrorMessage } from "#/api/errors";
import { Alert, AlertDescription, AlertTitle } from "#/components/Alert/Alert";
import { RetryButton } from "#/components/RetryButton/RetryButton";
import { chatWidthClass, useChatFullWidth } from "../hooks/useChatFullWidth";

type ForkNestedCallsAlertProps = {
	/** Empty during a retry, which keeps the last error on screen. */
	error: unknown;
	isRetrying: boolean;
	onRetry: () => void;
};

/** Warns above the composer that the calls of bash commands did not load. */
export const ForkNestedCallsAlert: React.FC<ForkNestedCallsAlertProps> = ({
	error,
	isRetrying,
	onRetry,
}) => {
	const [chatFullWidth] = useChatFullWidth();
	const [lastError, setLastError] = useState(error);
	if (error && error !== lastError) {
		setLastError(error);
	}
	const detail = getErrorDetail(lastError);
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
				<AlertTitle>
					Tool activity failed to load. A question or a plan may be missing.
				</AlertTitle>
				<AlertDescription>
					{getErrorMessage(lastError, "The server gave no reason.")}
					{detail && ` ${detail}`}
				</AlertDescription>
			</Alert>
		</div>
	);
};
