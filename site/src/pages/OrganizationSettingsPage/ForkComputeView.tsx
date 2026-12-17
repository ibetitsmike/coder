import { cn } from "cn";
import prettyBytes from "pretty-bytes";
import { useRef, useState } from "react";
import type {
	ForkComputeInstance,
	ForkComputeInventory,
} from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { Badge } from "#/components/Badge/Badge";
import { Button } from "#/components/Button/Button";
import { ConfirmDialog } from "#/components/Dialog/ConfirmDialog/ConfirmDialog";
import { EmptyState } from "#/components/EmptyState/EmptyState";
import { Loader } from "#/components/Loader/Loader";
import {
	SettingsHeader,
	SettingsHeaderDescription,
	SettingsHeaderTitle,
} from "#/components/SettingsHeader/SettingsHeader";
import { microsToDollars } from "#/utils/currency";
import { formatDate, parseDate } from "#/utils/time";

type Actions = {
	pending: boolean;
	onProbe: (instanceId: string) => void;
	onRevoke: (bindingId: string) => void;
};

type ForkComputeViewProps = Actions & {
	inventory: ForkComputeInventory | undefined;
	error: unknown;
};

/** Organization inventory for all compute types. */
export const ForkComputeView: React.FC<ForkComputeViewProps> = ({
	inventory,
	error,
	...actions
}) => (
	<>
		<SettingsHeader>
			<SettingsHeaderTitle>Compute</SettingsHeaderTitle>
			<SettingsHeaderDescription>
				Instances and consumer access in this organization. Usage and cost
				reflect the last observation.
			</SettingsHeaderDescription>
		</SettingsHeader>
		{Boolean(error) && (
			<ErrorAlert error={error} showDebugDetail={false} className="mb-4" />
		)}
		{!inventory && !error && <Loader />}
		{inventory &&
			(inventory.instances.length === 0 ? (
				<EmptyState message="No compute instances" />
			) : (
				<div className="flex flex-col gap-4">
					{inventory.instances.map((instance) => (
						<Instance
							key={instance.id}
							instance={instance}
							canManage={inventory.can_manage}
							stale={Boolean(error)}
							{...actions}
						/>
					))}
				</div>
			))}
	</>
);

const usd = new Intl.NumberFormat("en-US", {
	style: "currency",
	currency: "USD",
	maximumFractionDigits: 6,
});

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

type InstanceProps = Actions & {
	instance: ForkComputeInstance;
	canManage: boolean;
	stale: boolean;
};

const Instance: React.FC<InstanceProps> = ({
	instance,
	canManage,
	pending,
	stale,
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
						aria-disabled={pending || stale}
						aria-busy={pending}
						aria-label={`Probe ${name || instance.id}`}
						onClick={() => {
							if (!pending && !stale) onProbe(instance.id);
						}}
					>
						Probe
					</Button>
				)}
			</header>
			<InstanceMetadata instance={instance} />
			<ConsumerBindings
				instance={instance}
				canManage={canManage}
				pending={pending}
				stale={stale}
				onRevoke={onRevoke}
				heading={heading}
			/>
		</article>
	);
};

const InstanceMetadata: React.FC<Pick<InstanceProps, "instance">> = ({
	instance,
}) => {
	const { observed_at, usage, cost, operations } = instance;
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
				<dd>{timestamp(observed_at)}</dd>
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
						? usd.format(microsToDollars(cost))
						: "Not reported"}
				</dd>
			</div>
			<div>
				<dt>Limits</dt>
				<dd>{instance.limits || "Not reported"}</dd>
			</div>
			<div>
				<dt>Operations</dt>
				<dd>{operations.join(", ") || "None"}</dd>
			</div>
		</dl>
	);
};

type ConsumerBindingsProps = Omit<InstanceProps, "onProbe"> & {
	heading: React.RefObject<HTMLHeadingElement | null>;
};

const ConsumerBindings: React.FC<ConsumerBindingsProps> = ({
	instance: { bindings, name },
	canManage,
	pending,
	stale,
	onRevoke,
	heading,
}) => {
	const [selectedId, setSelectedId] = useState<string>();
	const selected = bindings.find((binding) => binding.id === selectedId);
	const trigger = useRef<HTMLButtonElement>(null);
	return (
		<>
			<h3 className="mt-4 mb-0 text-sm font-medium">
				Consumer bindings ({bindings.length})
			</h3>
			{bindings.map((binding) => (
				<div
					key={binding.id}
					className="mt-2 flex flex-wrap items-center gap-2 border-t pt-2"
				>
					<div className="grow">
						<strong>{binding.consumer}</strong> · {binding.operation} ·{" "}
						{binding.scope || "Unspecified scope"}
						<div className="text-xs text-content-secondary">
							Expires: {timestamp(binding.expires_at)}
						</div>
					</div>
					{canManage && (
						<Button
							size="sm"
							variant="outline"
							aria-label={`Revoke ${binding.operation} for ${binding.consumer} on ${name} (${binding.scope})`}
							disabled={pending || stale}
							onClick={(event) => {
								trigger.current = event.currentTarget;
								setSelectedId(binding.id);
							}}
						>
							Revoke
						</Button>
					)}
				</div>
			))}
			{canManage && selected && (
				<ConfirmDialog
					open
					type="delete"
					title="Revoke binding?"
					description={
						<span className="wrap-anywhere">
							Revoke <strong>{selected.operation}</strong> for{" "}
							<strong>{selected.consumer}</strong> on {name} ({selected.scope})?
							This prevents renewal but does not delete the instance.
							{stale && (
								<span role="alert" className="mt-2 block">
									The inventory is stale. You can revoke this binding once the
									inventory refreshes successfully.
								</span>
							)}
						</span>
					}
					confirmText="Revoke"
					disabled={pending || stale}
					onClose={() => setSelectedId(undefined)}
					onConfirm={() => {
						setSelectedId(undefined);
						onRevoke(selected.id);
					}}
					onCloseAutoFocus={(event) => {
						event.preventDefault();
						const button = trigger.current;
						if (button?.isConnected && !button.disabled) button.focus();
						else heading.current?.focus();
					}}
				/>
			)}
		</>
	);
};
