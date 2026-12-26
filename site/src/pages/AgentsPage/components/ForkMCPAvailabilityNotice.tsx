// This file is fork code: the fork-mcp-availability experiment's composer
// warning for issue #604. Upstream's AgentChatInput.tsx renders it once and
// only forwards values it already has in scope.

import { TriangleAlertIcon } from "lucide-react";
import type React from "react";
import { useContext } from "react";
import { useQueryClient } from "react-query";
import { invalidateMCPServerConfigQueries } from "#/api/queries/chats";
import type * as TypesGen from "#/api/typesGenerated";
import { Button } from "#/components/Button/Button";
import { Spinner } from "#/components/Spinner/Spinner";
import { toast } from "#/components/Toaster/toast";
import { DashboardContext } from "#/modules/dashboard/DashboardProvider";
import { useMCPOAuthFlow } from "../hooks/useMCPOAuthFlow";
import { getMCPMenuServers } from "./mcpMenuServers";

type SignedOutMCPServer = {
	server: TypesGen.MCPServerConfig;
	/** The server stays in the chat because an administrator requires it. */
	isRequired: boolean;
};

/**
 * Returns the servers the chat selected, or an administrator requires, whose
 * sign-in expired or is missing.
 */
export const forkSignedOutMCPServers = (
	servers: readonly TypesGen.MCPServerConfig[],
	selectedIds: readonly string[] | undefined,
): SignedOutMCPServer[] =>
	// The menu lists a signed-out server only when it is selected or required.
	getMCPMenuServers(servers, selectedIds)
		.filter(({ isDisconnected }) => isDisconnected)
		.map(({ server }) => ({
			server,
			isRequired: server.availability === "force_on",
		}));

type ForkMCPAvailabilityNoticeProps = {
	servers: readonly TypesGen.MCPServerConfig[];
	selectedIds?: readonly string[];
	organizationId?: string;
	isDisabled: boolean;
	onSelectionChange?: (ids: string[]) => void;
	/** Focuses the editor after an action that removes its own row. */
	onResolved: () => void;
};

/**
 * Warns about each selected or required MCP server whose sign-in expired or
 * is missing, and offers to reconnect it or to remove it from the chat.
 */
export const ForkMCPAvailabilityNotice: React.FC<
	ForkMCPAvailabilityNoticeProps
> = (props) => {
	// Upstream composer tests render without a DashboardProvider; treat that
	// as the experiment being off.
	const experiments = useContext(DashboardContext)?.experiments ?? [];
	const signedOut = experiments.includes("fork-mcp-availability")
		? forkSignedOutMCPServers(props.servers, props.selectedIds)
		: [];
	// The OAuth flow listens for popup messages, so it mounts only while a
	// server needs sign-in.
	if (signedOut.length === 0) {
		return null;
	}
	return <AvailabilityNotice {...props} signedOut={signedOut} />;
};

const AvailabilityNotice: React.FC<
	ForkMCPAvailabilityNoticeProps & { signedOut: readonly SignedOutMCPServer[] }
> = ({
	signedOut,
	selectedIds,
	organizationId,
	isDisabled,
	onSelectionChange,
	onResolved,
}) => {
	const queryClient = useQueryClient();
	const { connectingServerId, connect } = useMCPOAuthFlow({
		organizationId,
		onAuthComplete: () => {
			void invalidateMCPServerConfigQueries(queryClient);
		},
		onFlowSuccess: (server) => {
			toast.success(`Connected ${server.display_name}.`);
			onResolved();
		},
	});
	const removeServer =
		onSelectionChange && selectedIds
			? (id: string) => {
					onSelectionChange(selectedIds.filter((selected) => selected !== id));
					onResolved();
				}
			: undefined;

	return (
		<div
			role="status"
			className="flex flex-col gap-1 border-b border-border/70 px-3 py-1.5 text-xs text-content-warning"
		>
			{signedOut.map(({ server, isRequired }) => (
				<div key={server.id} className="flex items-start gap-1.5">
					<TriangleAlertIcon className="mt-1.25 size-3.5 shrink-0" />
					<span className="flex-1 py-1">
						Sign-in for {server.display_name} expired or is missing, so its
						tools are unavailable.
						{isRequired && " Your administrator requires this server."}
					</span>
					{organizationId && (
						<Button
							type="button"
							variant="outline"
							size="xs"
							className="shrink-0"
							// The OAuth flow tracks one popup; a second would close it.
							disabled={connectingServerId !== null}
							aria-label={`Reconnect ${server.display_name}`}
							onClick={() => connect(server)}
						>
							<Spinner
								loading={connectingServerId === server.id}
								size="sm"
								className="-my-1"
							/>
							Reconnect
						</Button>
					)}
					{!isRequired && removeServer && (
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
				</div>
			))}
		</div>
	);
};
