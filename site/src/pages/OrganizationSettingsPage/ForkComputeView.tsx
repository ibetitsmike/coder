import { useId, useLayoutEffect, useRef, useState } from "react";
import { computePageSize } from "#/api/forkCompute";
import type {
	ForkComputeInventory,
	OrganizationMemberWithUserData,
} from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { Button } from "#/components/Button/Button";
import { EmptyState } from "#/components/EmptyState/EmptyState";
import { Loader } from "#/components/Loader/Loader";
import { PaginationWidgetBase } from "#/components/PaginationWidget/PaginationWidgetBase";
import {
	SettingsHeader,
	SettingsHeaderDescription,
	SettingsHeaderTitle,
} from "#/components/SettingsHeader/SettingsHeader";
import { ApproveProfileDialog } from "./ForkComputeApproveDialog";
import {
	type ComputeActions,
	type ComputeControls,
	type ComputeDialog,
	ForkComputeCard,
} from "./ForkComputeCard";
import { ConnectInstanceDialog } from "./ForkComputeConnectDialog";
import { GrantAccessDialog } from "./ForkComputeGrantDialog";

type ForkComputeViewProps = ComputeActions & {
	organizationId: string;
	/**
	 * Undefined while loading, after a failed load or when the caller cannot
	 * manage compute.
	 */
	members: readonly OrganizationMemberWithUserData[] | undefined;
	membersError: unknown;
	onRetryMembers: () => void;
	pending: boolean;
	inventory: ForkComputeInventory | undefined;
	error: unknown;
	page: number;
	onPageChange: (page: number) => void;
};

/** Keeps inventory navigation available when the last workspace on a later page disappears. */
export const ForkComputeView: React.FC<ForkComputeViewProps> = ({
	organizationId,
	members,
	membersError,
	onRetryMembers,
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
	// A refresh can remove or disable the focused control in any commit. Without
	// this check, keyboard focus would fall back to the document body.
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
	const controls: ComputeControls = {
		"aria-disabled": pending || Boolean(error),
		"aria-describedby": status ? statusId : undefined,
	};
	const [dialog, setDialog] = useState<ComputeDialog>();
	// Losing access closes the form instead of reopening it after a later refresh.
	if (dialog && !inventory?.can_manage) {
		setDialog(undefined);
	}
	const opener = useRef<HTMLElement>(null);
	const openDialog = (trigger: HTMLElement, next: ComputeDialog) => {
		if (controls["aria-disabled"]) return;
		opener.current = trigger;
		setDialog(next);
	};
	const dialogProps = {
		organizationId,
		onClose: () => setDialog(undefined),
		onCloseAutoFocus: (event: Event) => {
			event.preventDefault();
			const trigger = opener.current;
			(trigger?.isConnected ? trigger : region.current)?.focus();
		},
	};
	return (
		<>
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
				<SettingsHeader
					actions={
						inventory?.can_manage && (
							<div className="flex flex-wrap gap-2">
								<Button
									variant="outline"
									{...controls}
									onClick={(event) =>
										openDialog(event.currentTarget, { kind: "approve" })
									}
								>
									Approve profile
								</Button>
								<Button
									{...controls}
									onClick={(event) =>
										openDialog(event.currentTarget, { kind: "connect" })
									}
								>
									Connect resource
								</Button>
							</div>
						)
					}
				>
					<SettingsHeaderTitle>Compute</SettingsHeaderTitle>
					<SettingsHeaderDescription>
						Resources and member access in this organization. Usage and cost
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
								page === 1
									? "No compute resources"
									: "No workspaces on this page"
							}
							description={
								page > 1
									? "Go to a previous page to see other compute resources."
									: inventory.can_manage
										? "Approve a profile for a service that already runs, then connect a resource."
										: undefined
							}
						/>
					) : (
						<div className="flex flex-col gap-4">
							{inventory.instances.map((instance) => (
								<ForkComputeCard
									key={instance.id}
									instance={instance}
									canManage={inventory.can_manage}
									stale={Boolean(error)}
									inventoryRegion={region}
									controls={controls}
									members={members}
									onOpenDialog={openDialog}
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
			{inventory && dialog?.kind === "approve" && (
				<ApproveProfileDialog
					{...dialogProps}
					profiles={inventory.profiles}
					types={inventory.types}
				/>
			)}
			{inventory && dialog?.kind === "connect" && (
				<ConnectInstanceDialog
					{...dialogProps}
					profiles={inventory.profiles}
					instance={dialog.instance}
				/>
			)}
			{inventory && dialog?.kind === "grant" && (
				<GrantAccessDialog
					{...dialogProps}
					instance={dialog.instance}
					members={members}
					membersError={membersError}
					onRetryMembers={onRetryMembers}
				/>
			)}
		</>
	);
};
