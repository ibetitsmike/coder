// This file is fork code for issue #604: with fork-mcp-availability the
// composer asks before it sends while an MCP server is signed out. Upstream's
// AgentChatInput.tsx asks the hook before it sends and renders the prompt once.

import { useState } from "react";
import type * as TypesGen from "#/api/typesGenerated";
import { Button } from "#/components/Button/Button";
import {
	type ChatSlashCommand,
	chatSlashCommandTriggerText,
} from "../utils/slashCommands";
import { useForkExperiment } from "./ChatElements/tools/forkToolUtils";
import type { ChatMessageInputRef } from "./ChatMessageInput/ChatMessageInput";
import { forkSignedOutMCPServers } from "./ForkMCPAvailabilityNotice";

type HeldSend = {
	/** The serialized editor state that the user was asked about. */
	editorState: string;
	busyBehavior?: TypesGen.ChatBusyBehavior;
};

type ForkMCPSendHold = {
	signedOut: ReturnType<typeof forkSignedOutMCPServers>;
	held: HeldSend | null;
	/** Holds the send and returns true when the user must answer first. */
	holdsSend: (
		editor: Pick<ChatMessageInputRef, "getValue" | "getEditorState"> | null,
		busyBehavior?: TypesGen.ChatBusyBehavior,
	) => boolean;
	/** Drops a held send when the message changes, so no answer covers new text. */
	onContentChange: (editorState: string) => void;
	release: () => void;
};

/**
 * Holds a send while a selected or required MCP server is signed out. The
 * built-in slash commands are not held, because they start no turn.
 */
export const useForkMCPSendHold = (
	servers: readonly TypesGen.MCPServerConfig[],
	selectedIds: readonly string[] | undefined,
	slashCommands: readonly ChatSlashCommand[] = [],
): ForkMCPSendHold => {
	const enabled = useForkExperiment("fork-mcp-availability");
	const signedOut = enabled
		? forkSignedOutMCPServers(servers, selectedIds)
		: [];
	const [held, setHeld] = useState<HeldSend | null>(null);
	// A send that was held for a server must not come back when the server
	// signs out again later.
	if (held && signedOut.length === 0) {
		setHeld(null);
	}

	return {
		signedOut,
		held,
		holdsSend: (editor, busyBehavior) => {
			const text = editor?.getValue().trim();
			const isCommand = slashCommands.some(
				(command) => text === chatSlashCommandTriggerText(command),
			);
			if (!editor || signedOut.length === 0 || isCommand) {
				return false;
			}
			setHeld({ editorState: editor.getEditorState(), busyBehavior });
			return true;
		},
		onContentChange: (editorState) =>
			setHeld((prev) => (prev?.editorState === editorState ? prev : null)),
		release: () => setHeld(null),
	};
};

const focusOnMount = (element: HTMLElement | null) => element?.focus();

const joinNames = (servers: readonly TypesGen.MCPServerConfig[]) =>
	new Intl.ListFormat("en").format(servers.map((s) => s.display_name));

type ForkMCPSendHoldPromptProps = {
	hold: ForkMCPSendHold;
	isDisabled: boolean;
	onSend: (
		busyBehavior: TypesGen.ChatBusyBehavior | undefined,
		forkSkipMCPServerIds: readonly string[],
	) => void;
	/** Puts the cursor back in the editor after Cancel. */
	onCancel: () => void;
};

/**
 * Asks whether a held message goes out without the signed-out optional
 * servers. A required server is never skipped, and the text says so.
 */
export const ForkMCPSendHoldPrompt: React.FC<ForkMCPSendHoldPromptProps> = ({
	hold: { held, signedOut, release },
	isDisabled,
	onSend,
	onCancel,
}) => {
	if (!held) {
		return null;
	}
	const optional = signedOut.filter((s) => !s.isRequired).map((s) => s.server);
	const required = signedOut.filter((s) => s.isRequired).map((s) => s.server);
	const cancel = () => {
		release();
		onCancel();
	};

	return (
		<div
			className="flex flex-wrap items-center gap-1.5 border-b border-border/70 px-3 py-1.5 text-xs text-content-warning"
			onKeyDown={(event) => {
				if (event.repeat) {
					// The key that sent the message is still down.
					event.preventDefault();
				} else if (event.key === "Escape") {
					// The composer's own Escape would interrupt the running turn.
					event.stopPropagation();
					cancel();
				}
			}}
		>
			<span role="alert" className="min-w-48 flex-1">
				{optional.length > 0 &&
					`Send this message without ${joinNames(optional)}? ${optional.length === 1 ? "It stays" : "They stay"} selected for later messages. `}
				{required.length > 0 &&
					`Your administrator requires ${joinNames(required)}, so the message still tries ${required.length === 1 ? "it" : "them"}.`}
			</span>
			<Button
				type="button"
				variant="outline"
				size="xs"
				disabled={isDisabled}
				onClick={() => {
					release();
					onSend(
						held.busyBehavior,
						optional.map((server) => server.id),
					);
				}}
			>
				{optional.length === 0
					? "Send anyway"
					: `Send without ${optional.length === 1 ? "it" : "them"}`}
			</Button>
			<Button
				ref={focusOnMount}
				type="button"
				variant="subtle"
				size="xs"
				onClick={cancel}
			>
				Cancel
			</Button>
		</div>
	);
};
