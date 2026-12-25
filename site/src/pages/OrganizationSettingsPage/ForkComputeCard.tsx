import { cn } from "cn";
import prettyBytes from "pretty-bytes";
import { useRef, useState } from "react";
import type {
	ForkComputeBinding,
	ForkComputeBindingStatus,
	ForkComputeInstance,
	OrganizationMemberWithUserData,
} from "#/api/typesGenerated";
import { Badge } from "#/components/Badge/Badge";
import { Button } from "#/components/Button/Button";
import { ConfirmDialog } from "#/components/Dialog/ConfirmDialog/ConfirmDialog";
import { formatCostMicros } from "#/utils/currency";
import { formatDate, parseDate } from "#/utils/time";

/** Requests that change one instance or its access. */
export type ComputeActions = {
	onProbe: (instanceId: string) => void;
	onRevoke: (bindingId: string) => void;
	onDisconnect: (instanceId: string) => void;
};

/** The form dialog that the page has open. */
export type ComputeDialog =
	| { kind: "approve" }
	| { kind: "connect"; instance?: ForkComputeInstance }
	| { kind: "grant"; instance: ForkComputeInstance };

/** Shared state of action buttons while the inventory is stale or updating. */
export type ComputeControls = {
	"aria-disabled": boolean;
	"aria-describedby": string | undefined;
};

const timestamp = (value: string | undefined) => {
	const date = parseDate(value);
	return date
		? formatDate(date, {
				locale: "en-US",
				timeZone: "UTC",
				timeZoneName: "short",
			})
		: "Unknown";
};

type ForkComputeCardProps = ComputeActions & {
	members: readonly OrganizationMemberWithUserData[] | undefined;
	onOpenDialog: (trigger: HTMLElement, dialog: ComputeDialog) => void;
	controls: ComputeControls;
	instance: ForkComputeInstance;
	canManage: boolean;
	stale: boolean;
	inventoryRegion: React.RefObject<HTMLElement | null>;
};

/** Shows one instance, its access and, for administrators, its actions. */
export const ForkComputeCard: React.FC<ForkComputeCardProps> = ({
	instance,
	canManage,
	controls,
	stale,
	inventoryRegion,
	members,
	onOpenDialog,
	onProbe,
	onRevoke,
	onDisconnect,
}) => {
	const { health, operations } = instance;
	const displayName = instance.name || instance.id;
	const canUseOperations = canManage && operations.length > 0;
	const heading = useRef<HTMLHeadingElement>(null);
	return (
		<article className="rounded-lg border p-5 text-sm wrap-anywhere">
			<header className="flex flex-wrap items-center gap-3">
				<h2 ref={heading} tabIndex={-1} className="m-0 text-base font-semibold">
					{displayName}
				</h2>
				<Badge variant="outline">{instance.type}</Badge>
				<Badge variant={health === "degraded" ? "warning" : "default"}>
					{stale ? "Stale" : health || "Unknown"}
				</Badge>
				{canManage && instance.management === "external" && (
					<div className="ml-auto flex flex-wrap gap-2">
						{canUseOperations && (
							<Button
								variant="outline"
								size="sm"
								{...controls}
								aria-label={`Probe ${displayName}`}
								onClick={() => {
									if (!controls["aria-disabled"]) onProbe(instance.id);
								}}
							>
								Probe
							</Button>
						)}
						{health === "disconnected" ? (
							<Button
								variant="outline"
								size="sm"
								{...controls}
								aria-label={`Reconnect ${displayName}`}
								onClick={(event) =>
									onOpenDialog(event.currentTarget, {
										kind: "connect",
										instance,
									})
								}
							>
								Reconnect
							</Button>
						) : (
							<ConfirmedAction
								label={`Disconnect ${displayName}`}
								actionText="Disconnect"
								title="Disconnect resource?"
								description={
									<>
										Disconnect <strong>{displayName}</strong>? This revokes all
										of its access. The external service and its data are kept.
									</>
								}
								staleText="You can disconnect this resource once the inventory refreshes successfully."
								controls={controls}
								stale={stale}
								onConfirm={() => onDisconnect(instance.id)}
								heading={heading}
								inventoryRegion={inventoryRegion}
							/>
						)}
					</div>
				)}
			</header>
			<InstanceMetadata instance={instance} />
			<div className="mt-4 flex flex-wrap items-center justify-between gap-2">
				<h3 className="m-0 font-medium">Access ({instance.bindings.length})</h3>
				{canUseOperations && (
					<Button
						variant="outline"
						size="sm"
						{...controls}
						aria-label={`Grant access to ${displayName}`}
						onClick={(event) =>
							onOpenDialog(event.currentTarget, { kind: "grant", instance })
						}
					>
						Grant access
					</Button>
				)}
			</div>
			{instance.bindings.map((binding) => {
				// Members see only their own access.
				const consumer = canManage
					? (members?.find((member) => member.user_id === binding.consumer)
							?.username ?? binding.consumer)
					: "You";
				return (
					<BindingRow key={binding.id} binding={binding} consumer={consumer}>
						{canManage && (
							<ConfirmedAction
								label={`Revoke ${binding.operation} for ${consumer} on ${displayName} (${binding.scope})`}
								actionText="Revoke"
								title="Revoke access?"
								description={
									<>
										Revoke <strong>{binding.operation}</strong> for{" "}
										<strong>{consumer}</strong> on {displayName} (
										{binding.scope})? This prevents renewal but does not
										disconnect the resource.
									</>
								}
								staleText="You can revoke this access once the inventory refreshes successfully."
								controls={controls}
								stale={stale}
								onConfirm={() => onRevoke(binding.id)}
								heading={heading}
								inventoryRegion={inventoryRegion}
							/>
						)}
					</BindingRow>
				);
			})}
		</article>
	);
};

type InstanceMetadataProps = Pick<ForkComputeCardProps, "instance">;

const InstanceMetadata: React.FC<InstanceMetadataProps> = ({ instance }) => {
	const { usage, cost } = instance;
	return (
		<dl
			className={cn(
				"mt-4 grid grid-cols-2 gap-4 md:grid-cols-3 xl:grid-cols-4",
				"[&_dt]:text-xs [&_dt]:text-content-secondary",
			)}
		>
			<div>
				<dt>Profile</dt>
				<dd>
					{instance.profile
						? `${instance.profile} v${instance.version}`
						: "N/A"}
				</dd>
			</div>
			<div>
				<dt>Owner</dt>
				<dd>
					{instance.management === "external"
						? "This organization"
						: instance.owner || "Unknown"}
				</dd>
			</div>
			<div>
				<dt>Operator</dt>
				<dd>{instance.operator || "Unknown"}</dd>
			</div>
			<div>
				<dt>Last observed</dt>
				<dd>{timestamp(instance.observed_at)}</dd>
			</div>
			<div>
				<dt>Management</dt>
				<dd>{instance.management || "Unknown"}</dd>
			</div>
			<div>
				<dt>Lifetime</dt>
				<dd>{instance.lifetime || "Unknown"}</dd>
			</div>
			<div>
				<dt>Usage</dt>
				<dd>
					{usage !== undefined && Number.isFinite(usage)
						? prettyBytes(usage)
						: "Not reported"}
				</dd>
			</div>
			<div>
				<dt>Cost (USD)</dt>
				<dd>
					{cost !== undefined && Number.isFinite(cost)
						? formatCostMicros(cost, "exact")
						: "Not reported"}
				</dd>
			</div>
			<div>
				<dt>Limits</dt>
				<dd>{instance.limits || "Not reported"}</dd>
			</div>
			<div>
				<dt>Operations</dt>
				<dd>{instance.operations.join(", ") || "None"}</dd>
			</div>
		</dl>
	);
};

const bindingStatusLabels: Partial<
	Record<ForkComputeBindingStatus, { label: string; help: string }>
> = {
	expired: { label: "Expired", help: "This access has expired." },
	membership_changed: {
		label: "Paused",
		help: "The member's roles or membership changed. Restoring the same roles resumes this access.",
	},
	turn_ended: {
		label: "Turn ended",
		help: "The chat turn that this access was for is over.",
	},
};

type BindingRowProps = React.PropsWithChildren<{
	binding: ForkComputeBinding;
	consumer: string;
}>;

const BindingRow: React.FC<BindingRowProps> = ({
	binding,
	consumer,
	children,
}) => {
	const status = binding.status && bindingStatusLabels[binding.status];
	return (
		<div className="mt-2 flex flex-wrap items-center gap-2 border-t pt-2">
			<div className="grow">
				<strong>{consumer}</strong> · {binding.operation} ·{" "}
				{binding.scope || "Unspecified scope"}
				<div className="text-xs text-content-secondary">
					Expires: {timestamp(binding.expires_at)}
				</div>
				{status && (
					<div className="mt-1 flex flex-wrap items-center gap-2 text-xs text-content-secondary">
						<Badge size="sm">{status.label}</Badge>
						{status.help}
					</div>
				)}
			</div>
			{children}
		</div>
	);
};

type ConfirmedActionProps = Pick<
	ForkComputeCardProps,
	"controls" | "stale" | "inventoryRegion"
> & {
	label: string;
	actionText: string;
	title: string;
	description: React.ReactNode;
	/** Shown when the inventory goes stale while the dialog is open. */
	staleText: string;
	onConfirm: () => void;
	heading: React.RefObject<HTMLHeadingElement | null>;
};

const focusDescription = (element: HTMLSpanElement | null) => element?.focus();

const ConfirmedAction: React.FC<ConfirmedActionProps> = ({
	label,
	actionText,
	title,
	description,
	staleText,
	controls,
	stale,
	inventoryRegion,
	onConfirm,
	heading,
}) => {
	const [open, setOpen] = useState(false);
	const trigger = useRef<HTMLButtonElement>(null);
	return (
		<>
			<Button
				{...controls}
				size="sm"
				variant="outline"
				aria-label={label}
				onClick={(event) => {
					if (controls["aria-disabled"]) return;
					trigger.current = event.currentTarget;
					setOpen(true);
				}}
			>
				{actionText}
			</Button>
			{open && (
				<ConfirmDialog
					open
					type="delete"
					title={title}
					description={
						<span
							className="block wrap-anywhere"
							tabIndex={-1}
							ref={stale ? focusDescription : undefined}
						>
							{description}
							{stale && (
								<span role="alert" className="mt-2 block">
									The inventory is stale. {staleText}
								</span>
							)}
						</span>
					}
					confirmText={actionText}
					disabled={controls["aria-disabled"]}
					onClose={() => setOpen(false)}
					onConfirm={() => {
						setOpen(false);
						onConfirm();
					}}
					onCloseAutoFocus={(event) => {
						event.preventDefault();
						const button = trigger.current;
						if (button?.isConnected && button.ariaDisabled !== "true") {
							button.focus();
						} else {
							(heading.current ?? inventoryRegion.current)?.focus();
						}
					}}
				/>
			)}
		</>
	);
};
