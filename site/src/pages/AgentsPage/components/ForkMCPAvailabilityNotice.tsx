// This file is fork code: the fork-mcp-availability experiment's composer
// notice for issue #604. Upstream's AgentChatInput.tsx calls
// useForkMCPSendHold once, asks it before each send, and renders
// ForkMCPAvailabilityNotice once, forwarding only values it already has.

import { TriangleAlertIcon } from "lucide-react";
import type React from "react";
import { useContext, useRef, useState } from "react";
import { useQueryClient } from "react-query";
import { invalidateMCPServerConfigQueries } from "#/api/queries/chats";
import type * as TypesGen from "#/api/typesGenerated";
import { Button } from "#/components/Button/Button";
import { Spinner } from "#/components/Spinner/Spinner";
import { toast } from "#/components/Toaster/toast";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { useMCPOAuthFlow } from "../hooks/useMCPOAuthFlow";
import { getMCPMenuServers } from "./mcpMenuServers";

type PendingSend = { busyBehavior?: TypesGen.ChatBusyBehavior };

type ForkSend = (
	busyBehavior?: TypesGen.ChatBusyBehavior,
	forkSkipMCPServerIds?: readonly string[],
) => void;

/**
 * Returns the request field that leaves these MCP servers out of one turn,
 * or nothing when no server is skipped.
 */
export const forkSkipMCPServerIdsField = (
	ids: readonly string[] | undefined,
): { fork_skip_mcp_server_ids?: string[] } =>
	ids && ids.length > 0 ? { fork_skip_mcp_server_ids: [...ids] } : {};

/**
 * Returns the send arguments after the message. The skip list is added only
 * when servers are skipped, so other sends keep their upstream arguments.
 */
export const forkSendArgs = (
	busyBehavior: TypesGen.ChatBusyBehavior | undefined,
	forkSkipMCPServerIds: readonly string[] | undefined,
): Parameters<ForkSend> =>
	forkSkipMCPServerIds ? [busyBehavior, forkSkipMCPServerIds] : [busyBehavior];

const isOptional = (server: TypesGen.MCPServerConfig) =>
	server.availability !== "force_on";

type ForkMCPSendHold = {
	/** Selected or required servers whose sign-in expired or is missing. */
	unavailable: readonly TypesGen.MCPServerConfig[];
	selectedIds: readonly string[] | undefined;
	pending: PendingSend | null;
	/**
	 * Returns true when the send must wait for the user to choose. A send
	 * after "Send without it" passes once.
	 */
	hold: (busyBehavior?: TypesGen.ChatBusyBehavior) => boolean;
	confirm: (send: ForkSend) => void;
	cancel: () => void;
};

/**
 * Holds a send while a selected or admin-required MCP server needs sign-in,
 * so the user chooses to reconnect, remove it, or send this turn without it.
 * The selection is never changed here: a held send that the user confirms
 * keeps the server selected, and passes the optional servers' IDs so the
 * server leaves them out of that turn even if sign-in recovers first. An
 * administrator-required server is never skipped.
 */
export const useForkMCPSendHold = (
	servers: readonly TypesGen.MCPServerConfig[],
	selectedIds: readonly string[] | undefined,
): ForkMCPSendHold => {
	// Upstream composer tests render without a DashboardProvider; treat that
	// as the experiment being off.
	const experiments = useContext(DashboardContext)?.experiments ?? [];
	const enabled = experiments.includes("fork-mcp-availability");
	const unavailable = enabled
		? getMCPMenuServers(servers, selectedIds)
				.filter(
					({ isSelected, isDisconnected }) => isSelected && isDisconnected,
				)
				.map(({ server }) => server)
		: [];
	const [pending, setPending] = useState<PendingSend | null>(null);
	const passOnceRef = useRef(false);

	if (pending && unavailable.length === 0) {
		setPending(null);
	}

	return {
		unavailable,
		selectedIds,
		pending,
		hold: (busyBehavior) => {
			if (passOnceRef.current) {
				passOnceRef.current = false;
				return false;
			}
			if (unavailable.length === 0) {
				return false;
			}
			setPending({ busyBehavior });
			return true;
		},
		confirm: (send) => {
			const busyBehavior = pending?.busyBehavior;
			setPending(null);
			passOnceRef.current = true;
			const skipIds = unavailable.filter(isOptional).map(({ id }) => id);
			send(busyBehavior, skipIds.length > 0 ? skipIds : undefined);
			// The send can stop before it asks again, such as for an empty
			// message; the pass must not carry over to a later send.
			passOnceRef.current = false;
		},
		cancel: () => setPending(null),
	};
};

const focusOnMount = (element: HTMLElement | null) => {
	element?.focus();
};

const joinNames = (servers: readonly TypesGen.MCPServerConfig[]) =>
	new Intl.ListFormat("en", { type: "conjunction" }).format(
		servers.map((server) => server.display_name),
	);

type ForkMCPAvailabilityNoticeProps = {
	hold: ForkMCPSendHold;
	organizationId?: string;
	isDisabled: boolean;
	onSelectionChange?: (ids: string[]) => void;
	onSend: ForkSend;
	/** Runs after the user cancels a held send, to return focus. */
	onCancel?: () => void;
};

/**
 * Lists the selected or required MCP servers whose sign-in expired or is
 * missing, with reconnect and remove actions, and asks before a held send.
 * Renders nothing when every server is available.
 */
export const ForkMCPAvailabilityNotice: React.FC<
	ForkMCPAvailabilityNoticeProps
> = (props) => {
	// The OAuth flow hook listens for popup messages, so it mounts only while
	// a server needs sign-in.
	if (props.hold.unavailable.length === 0) {
		return null;
	}
	return <AvailabilityNotice {...props} />;
};

const AvailabilityNotice: React.FC<ForkMCPAvailabilityNoticeProps> = ({
	hold,
	organizationId,
	isDisabled,
	onSelectionChange,
	onSend,
	onCancel,
}) => {
	const queryClient = useQueryClient();
	const { connectingServerId, connect } = useMCPOAuthFlow({
		organizationId,
		onAuthComplete: () => {
			void invalidateMCPServerConfigQueries(queryClient);
		},
		onFlowSuccess: (server) => {
			toast.success(`Connected ${server.display_name}.`);
		},
	});
	const { selectedIds } = hold;
	const removeServer =
		onSelectionChange && selectedIds
			? (id: string) =>
					onSelectionChange(selectedIds.filter((selected) => selected !== id))
			: undefined;
	const optional = hold.unavailable.filter(isOptional);
	const required = hold.unavailable.filter((server) => !isOptional(server));
	const isSingle = optional.length === 1;

	return (
		<div className="flex flex-col gap-1 border-b border-border/70 px-3 py-1.5 text-xs text-content-warning">
			<ul aria-label="Unavailable MCP servers" className="m-0 list-none p-0">
				{hold.unavailable.map((server) => {
					const isForceOn = server.availability === "force_on";
					const isConnecting = connectingServerId === server.id;
					return (
						<li key={server.id} className="flex items-start gap-1.5 py-0.5">
							<TriangleAlertIcon className="mt-px size-3.5 shrink-0" />
							<span className="flex-1">
								Sign-in for {server.display_name} expired or is missing, so its
								tools are unavailable.
								{isForceOn && " Your administrator requires this server."}
							</span>
							{organizationId && (
								<Button
									type="button"
									variant="subtle"
									size="xs"
									className="shrink-0"
									// The OAuth flow tracks one popup, so a second reconnect
									// would close the first.
									disabled={connectingServerId !== null}
									aria-label={`Reconnect ${server.display_name}`}
									onClick={() => connect(server)}
								>
									<Spinner loading={isConnecting} size="sm" />
									Reconnect
								</Button>
							)}
							{!isForceOn && removeServer && (
								<Button
									type="button"
									variant="subtle"
									size="xs"
									className="shrink-0"
									disabled={isDisabled}
									aria-label={`Remove ${server.display_name} from this chat`}
									onClick={() => removeServer(server.id)}
								>
									Remove
								</Button>
							)}
						</li>
					);
				})}
			</ul>
			{hold.pending && (
				<div className="flex flex-wrap items-center gap-1.5 pl-5">
					<span role="alert" className="flex-1">
						{optional.length > 0 && (
							<>
								Send this message without {joinNames(optional)}?{" "}
								{isSingle ? "It stays" : "They stay"} selected for later
								messages.
							</>
						)}
						{optional.length > 0 && required.length > 0 && " "}
						{required.length > 0 &&
							`Your administrator requires ${joinNames(required)}, so this message still tries ${required.length === 1 ? "it" : "them"}.`}
					</span>
					<Button
						type="button"
						variant="outline"
						size="xs"
						disabled={isDisabled}
						onClick={() => hold.confirm(onSend)}
					>
						{optional.length === 0
							? "Send anyway"
							: `Send without ${isSingle ? "it" : "them"}`}
					</Button>
					{/* Focus starts on Cancel, so a held or repeated Enter cannot
					    confirm the send. */}
					<Button
						ref={focusOnMount}
						type="button"
						variant="subtle"
						size="xs"
						onClick={() => {
							hold.cancel();
							onCancel?.();
						}}
					>
						Cancel
					</Button>
				</div>
			)}
		</div>
	);
};
