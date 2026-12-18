import { cn } from "cn";
import prettyBytes from "pretty-bytes";
import { useId, useLayoutEffect, useRef, useState } from "react";
import { computePageSize } from "#/api/forkCompute";
import type {
	ForkComputeBinding,
	ForkComputeInstance,
	ForkComputeInventory,
} from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { Badge } from "#/components/Badge/Badge";
import { Button } from "#/components/Button/Button";
import { ConfirmDialog } from "#/components/Dialog/ConfirmDialog/ConfirmDialog";
import { EmptyState } from "#/components/EmptyState/EmptyState";
import { Loader } from "#/components/Loader/Loader";
import { PaginationWidgetBase } from "#/components/PaginationWidget/PaginationWidgetBase";
import {
	SettingsHeader,
	SettingsHeaderDescription,
	SettingsHeaderTitle,
} from "#/components/SettingsHeader/SettingsHeader";
import { formatCostMicros } from "#/utils/currency";
import { formatDate, parseDate } from "#/utils/time";

type Actions = {
	onProbe: (instanceId: string) => void;
	onRevoke: (bindingId: string) => void;
};

type ForkComputeViewProps = Actions & {
	pending: boolean;
	inventory: ForkComputeInventory | undefined;
	error: unknown;
	page: number;
	onPageChange: (page: number) => void;
};

/** Keeps inventory navigation available when the last workspace on a later page disappears. */
export const ForkComputeView: React.FC<ForkComputeViewProps> = ({
	inventory,
	error,
	page,
	onPageChange,
	pending,
	...actions
}) => {
	const region = useRef<HTMLElement>(null);
	const count = inventory?.workspace_count ?? 0;
	const totalPages = Math.max(page, Math.ceil(count / computePageSize));
	const statusId = useId();
	const status = pending
		? "Updating compute inventory…"
		: inventory && error
			? "Actions are unavailable until the inventory refreshes successfully."
			: undefined;
	const lastFocusedElement = useRef<HTMLElement | null>(null);
	useLayoutEffect(() => {
		const element = lastFocusedElement.current;
		if (!element || (element.isConnected && !element.matches(":disabled"))) {
			return;
		}
		lastFocusedElement.current = null;
		if (
			document.activeElement === document.body ||
			document.activeElement === element
		) {
			region.current?.focus();
		}
	});
	const controls: ActionControls = {
		"aria-disabled": pending || Boolean(error),
		"aria-describedby": status ? statusId : undefined,
	};
	return (
		<section
			aria-label="Compute inventory"
			ref={region}
			tabIndex={-1}
			onFocusCapture={(event) => {
				lastFocusedElement.current = event.target;
			}}
			onBlurCapture={({ target }) => {
				queueMicrotask(() => {
					if (
						lastFocusedElement.current === target &&
						document.activeElement !== target
					) {
						lastFocusedElement.current = null;
					}
				});
			}}
		>
			<SettingsHeader>
				<SettingsHeaderTitle>Compute</SettingsHeaderTitle>
				<SettingsHeaderDescription>
					Instances and consumer access in this organization. Usage and cost
					reflect the last observation.
				</SettingsHeaderDescription>
			</SettingsHeader>
			<p role="status" id={statusId} className="empty:m-0">
				{status}
			</p>
			{Boolean(error) && (
				<ErrorAlert error={error} showDebugDetail={false} className="mb-4" />
			)}
			{!inventory && !error && <Loader />}
			{inventory &&
				(inventory.instances.length === 0 ? (
					<EmptyState
						message={
							page === 1 ? "No compute instances" : "No workspaces on this page"
						}
						description={
							page > 1
								? "Go to a previous page to see other compute instances."
								: undefined
						}
					/>
				) : (
					<div className="flex flex-col gap-4">
						{inventory.instances.map((instance) => (
							<Instance
								key={instance.id}
								instance={instance}
								canManage={inventory.can_manage}
								stale={Boolean(error)}
								inventoryRegion={region}
								controls={controls}
								{...actions}
							/>
						))}
					</div>
				))}
			{totalPages > 1 && (
				<div className="mt-4">
					<PaginationWidgetBase
						currentPage={page}
						pageSize={computePageSize}
						totalRecords={count}
						totalPages={totalPages}
						onPageChange={(nextPage) => {
							region.current?.focus();
							onPageChange(nextPage);
						}}
					/>
				</div>
			)}
		</section>
	);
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

type ActionControls = {
	"aria-disabled": boolean;
	"aria-describedby": string | undefined;
};

type InstanceProps = Actions & {
	controls: ActionControls;
	instance: ForkComputeInstance;
	canManage: boolean;
	stale: boolean;
	inventoryRegion: React.RefObject<HTMLElement | null>;
};

const Instance: React.FC<InstanceProps> = ({
	instance,
	canManage,
	controls,
	stale,
	inventoryRegion,
	onProbe,
	onRevoke,
}) => {
	const { name, health, operations } = instance;
	const heading = useRef<HTMLHeadingElement>(null);
	return (
		<article className="rounded-lg border p-5 text-sm wrap-anywhere">
			<header className="flex flex-wrap items-center gap-3">
				<h2 ref={heading} tabIndex={-1} className="m-0 text-base font-semibold">
					{name || instance.id}
				</h2>
				<Badge variant="outline">{instance.type}</Badge>
				<Badge variant={health === "degraded" ? "warning" : "default"}>
					{stale ? "Stale" : health || "Unknown"}
				</Badge>
				{canManage && operations.length > 0 && (
					<Button
						variant="outline"
						size="sm"
						className="ml-auto"
						{...controls}
						aria-label={`Probe ${name || instance.id}`}
						onClick={() => {
							if (!controls["aria-disabled"]) onProbe(instance.id);
						}}
					>
						Probe
					</Button>
				)}
			</header>
			<InstanceMetadata instance={instance} />
			<h3 className="mt-4 mb-0 font-medium">
				Consumer bindings ({instance.bindings.length})
			</h3>
			{instance.bindings.map((binding) => (
				<BindingRow key={binding.id} binding={binding}>
					{canManage && (
						<RevokeBinding
							binding={binding}
							instanceName={name}
							controls={controls}
							stale={stale}
							onRevoke={onRevoke}
							heading={heading}
							inventoryRegion={inventoryRegion}
						/>
					)}
				</BindingRow>
			))}
		</article>
	);
};

type InstanceMetadataProps = Pick<InstanceProps, "instance">;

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
				<dd>{instance.owner || "Unknown"}</dd>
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

type BindingRowProps = React.PropsWithChildren<{
	binding: ForkComputeBinding;
}>;

const BindingRow: React.FC<BindingRowProps> = ({ binding, children }) => (
	<div className="mt-2 flex flex-wrap items-center gap-2 border-t pt-2">
		<div className="grow">
			<strong>{binding.consumer}</strong> · {binding.operation} ·{" "}
			{binding.scope || "Unspecified scope"}
			<div className="text-xs text-content-secondary">
				Expires: {timestamp(binding.expires_at)}
			</div>
		</div>
		{children}
	</div>
);

type RevokeBindingProps = Pick<
	InstanceProps,
	"controls" | "stale" | "onRevoke" | "inventoryRegion"
> & {
	binding: ForkComputeBinding;
	instanceName: string;
	heading: React.RefObject<HTMLHeadingElement | null>;
};

const focusDescription = (element: HTMLSpanElement | null) => element?.focus();

const RevokeBinding: React.FC<RevokeBindingProps> = ({
	binding,
	instanceName,
	controls,
	stale,
	inventoryRegion,
	onRevoke,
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
				aria-label={`Revoke ${binding.operation} for ${binding.consumer} on ${instanceName} (${binding.scope})`}
				onClick={(event) => {
					if (controls["aria-disabled"]) return;
					trigger.current = event.currentTarget;
					setOpen(true);
				}}
			>
				Revoke
			</Button>
			{open && (
				<ConfirmDialog
					open
					type="delete"
					title="Revoke binding?"
					description={
						<span
							className="block wrap-anywhere"
							tabIndex={-1}
							ref={stale ? focusDescription : undefined}
						>
							Revoke <strong>{binding.operation}</strong> for{" "}
							<strong>{binding.consumer}</strong> on {instanceName} (
							{binding.scope})? This prevents renewal but does not delete the
							instance.
							{stale && (
								<span role="alert" className="mt-2 block">
									The inventory is stale. You can revoke this binding once the
									inventory refreshes successfully.
								</span>
							)}
						</span>
					}
					confirmText="Revoke"
					disabled={controls["aria-disabled"]}
					onClose={() => setOpen(false)}
					onConfirm={() => {
						setOpen(false);
						onRevoke(binding.id);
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
