// This file is fork code: the fork-secret-warnings composer warning.
// Upstream's AgentChatInput.tsx calls useForkSecretWarning, asks it before it
// sends, and renders ForkSecretWarning once in the composer.

import { TriangleAlertIcon } from "lucide-react";
import type React from "react";
import { useRef, useState } from "react";
import type { ChatBusyBehavior } from "#/api/typesGenerated";
import { Button } from "#/components/Button/Button";
import { useForkSecretWarningsEnabled } from "../hooks/useForkSecretGuards";
import {
	forkSecretLabels,
	hasForkSecret,
	scanForkSecrets,
} from "../utils/forkSecretScan";

type HeldSend = {
	/** The trimmed text the user reviews. */
	text: string;
	busyBehavior?: ChatBusyBehavior;
};

type ForkSecretWarningState = {
	/** The kinds of credentials the editor text seems to hold, never values. */
	labels: readonly string[];
	/** The send waiting for Edit or Send anyway, if any. */
	held: HeldSend | null;
	/** Rescans after every editor change. An edit drops a held send. */
	onContentChange: (content: string) => void;
	/**
	 * Returns true and holds the send when text looks like it holds a
	 * credential and the user has not chosen Send anyway for exactly it.
	 */
	holdsSend: (text: string, busyBehavior?: ChatBusyBehavior) => boolean;
	/** Drops the held send without sending. */
	release: () => void;
	/** Sends the held text once through submit, skipping the warning. */
	sendAnyway: (submit: (busyBehavior?: ChatBusyBehavior) => void) => void;
};

const sameLabels = (a: readonly string[], b: readonly string[]) =>
	a.length === b.length && a.every((label, i) => label === b[i]);

export const useForkSecretWarning = (): ForkSecretWarningState => {
	const enabled = useForkSecretWarningsEnabled();
	const [labels, setLabels] = useState<readonly string[]>([]);
	const [held, setHeld] = useState<HeldSend | null>(null);
	// Set only while sendAnyway runs submit, so the override covers that one
	// send of the reviewed text and nothing typed or sent later.
	const approvedTextRef = useRef<string | null>(null);

	const onContentChange = (content: string) => {
		if (!enabled) {
			return;
		}
		const next = forkSecretLabels(scanForkSecrets(content));
		setLabels((prev) => (sameLabels(prev, next) ? prev : next));
		const trimmed = content.trim();
		setHeld((prev) => (prev && prev.text !== trimmed ? null : prev));
	};

	const holdsSend = (text: string, busyBehavior?: ChatBusyBehavior) => {
		if (!enabled || approvedTextRef.current === text || !hasForkSecret(text)) {
			return false;
		}
		setHeld({ text, busyBehavior });
		return true;
	};

	const sendAnyway = (submit: (busyBehavior?: ChatBusyBehavior) => void) => {
		if (!held) {
			return;
		}
		setHeld(null);
		approvedTextRef.current = held.text;
		try {
			submit(held.busyBehavior);
		} catch (error) {
			approvedTextRef.current = null;
			throw error;
		}
		approvedTextRef.current = null;
	};

	return {
		labels: enabled ? labels : [],
		held: enabled ? held : null,
		onContentChange,
		holdsSend,
		release: () => setHeld(null),
		sendAnyway,
	};
};

type ForkSecretWarningProps = {
	warning: ForkSecretWarningState;
	/** The composer's send, run once by Send anyway. */
	onSend: (busyBehavior?: ChatBusyBehavior) => void;
	/** Puts the cursor back in the editor after Edit. */
	onEdit: () => void;
};

/**
 * Names the kinds of credentials the message seems to hold, and holds a send
 * until the user picks Edit or Send anyway. It never shows the values; the
 * editor highlights them in place.
 */
export const ForkSecretWarning: React.FC<ForkSecretWarningProps> = ({
	warning,
	onSend,
	onEdit,
}) => {
	if (warning.labels.length === 0 && !warning.held) {
		return null;
	}
	const kinds = warning.labels.join(", ");
	return (
		<div
			role="status"
			className="flex items-start gap-1.5 border-b border-border/70 px-3 py-1.5 text-xs text-content-warning"
		>
			<TriangleAlertIcon className="mt-px size-3.5 shrink-0" />
			<span className="flex-1">
				{warning.held
					? `This message looks like it contains a credential${kinds ? ` (${kinds})` : ""}. Edit it, or send it anyway.`
					: `This message looks like it contains a credential (${kinds}). It is highlighted below and is not saved as a draft.`}
			</span>
			{warning.held && (
				<>
					<Button
						type="button"
						variant="outline"
						size="xs"
						className="shrink-0"
						onClick={() => {
							warning.release();
							onEdit();
						}}
					>
						Edit
					</Button>
					<Button
						type="button"
						variant="subtle"
						size="xs"
						className="shrink-0"
						onClick={() => warning.sendAnyway(onSend)}
					>
						Send anyway
					</Button>
				</>
			)}
		</div>
	);
};
