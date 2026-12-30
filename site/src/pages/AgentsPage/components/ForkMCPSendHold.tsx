// This file is fork code for issue #604: with fork-mcp-availability the
// composer asks before it sends while an MCP server is signed out. Upstream's
// AgentChatInput.tsx asks the hook before it sends and renders the prompt once.

import { useRef, useState } from "react";
import { useQuery } from "react-query";
import { mcpServerConfigs } from "#/api/queries/chats";
import type * as TypesGen from "#/api/typesGenerated";
import { Button } from "#/components/Button/Button";
import { buildChatInputContent } from "../utils/chatInputContent";
import type { ChatSlashCommand } from "../utils/slashCommands";
import { findBuiltInChatCommand } from "./ChatConversation/submitChatTurn";
import { useForkExperiment } from "./ChatElements/tools/forkToolUtils";
import type { ChatMessageInputRef } from "./ChatMessageInput/ChatMessageInput";
import { forkSignedOutMCPServers } from "./ForkMCPAvailabilityNotice";

type HeldSend = {
	/** The serialized editor state that the user was asked about. */
	editorState: string;
	busyBehavior?: TypesGen.ChatBusyBehavior;
};

type ForkMCPSendHold = {
	/** The first server list is loading, so no send may start yet. */
	isWaitingForServers: boolean;
	signedOut: ReturnType<typeof forkSignedOutMCPServers>;
	held: HeldSend | null;
	/** The editor sets it to the built-in commands that no skill takes over. */
	availableCommandsRef: React.RefObject<readonly ChatSlashCommand[] | null>;
	/** Holds the send and returns true when the user must answer first. */
	holdsSend: (
		editor: ChatMessageInputRef | null,
		hasUploads: boolean,
		busyBehavior?: TypesGen.ChatBusyBehavior,
	) => boolean;
	/** Drops a held send when the message changes, so no answer covers new text. */
	onContentChange: (editorState: string) => void;
	release: () => void;
};

/**
 * Holds a send while a selected or required MCP server is signed out. A send
 * that runs a built-in slash command is not held, because it starts no turn.
 */
export const useForkMCPSendHold = (
	servers: readonly TypesGen.MCPServerConfig[],
	selectedIds: readonly string[] | undefined,
	organizationId = "",
): ForkMCPSendHold => {
	const enabled = useForkExperiment("fork-mcp-availability");
	// The page fetches the list. This only watches that query.
	const { isLoading, isFetched, failureCount } = useQuery({
		...mcpServerConfigs(organizationId),
		enabled: false,
	});
	// A failed attempt ends the wait, so a broken list never blocks a send.
	const isWaitingForServers =
		enabled &&
		Boolean(selectedIds?.length) &&
		isLoading &&
		!isFetched &&
		failureCount === 0;
	const signedOut = enabled
		? forkSignedOutMCPServers(servers, selectedIds)
		: [];
	const [held, setHeld] = useState<HeldSend | null>(null);
	const availableCommandsRef = useRef<readonly ChatSlashCommand[]>(null);
	// A send that was held for a server must not come back when the server
	// signs out again later.
	if (held && signedOut.length === 0) {
		setHeld(null);
	}

	return {
		isWaitingForServers,
		signedOut,
		held,
		availableCommandsRef,
		holdsSend: (editor, hasUploads, busyBehavior) => {
			if (!editor || signedOut.length === 0) {
				return false;
			}
			const { content } = buildChatInputContent({
				message: editor.getValue(),
				composerParts: editor.getContentParts(),
			});
			const command = findBuiltInChatCommand(content, undefined);
			if (
				command &&
				!hasUploads &&
				availableCommandsRef.current?.includes(command)
			) {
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
