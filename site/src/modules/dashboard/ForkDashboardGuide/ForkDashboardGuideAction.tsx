import { isAxiosError } from "axios";
import { useId, useRef, useState } from "react";
import { useMutation, useQueryClient } from "react-query";
import { Link } from "react-router";
import { createChat } from "#/api/queries/chats";
import { confirmForkDashboardGuideMutation } from "#/api/queries/forkDashboardGuide";
import type { Organization } from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { Button } from "#/components/Button/Button";
import { ConfirmDialog } from "#/components/Dialog/ConfirmDialog/ConfirmDialog";
import { Label } from "#/components/Label/Label";
import { RadioGroup, RadioGroupItem } from "#/components/RadioGroup/RadioGroup";
import { Textarea } from "#/components/Textarea/Textarea";

/** Names an organization by its unique name, with its display name when it has another one. */
const uniqueLabel = ({ name, display_name }: Organization): string =>
	display_name && display_name !== name ? `${display_name} (${name})` : name;

/** The exact target the user reviewed. The organization is part of it, so a confirmation never goes to an organization the user did not review. */
type Target = Readonly<{ organization: Organization; message: string }>;

type ForkDashboardGuideActionProps = {
	/** The organizations the user is a member of. */
	organizations: readonly Organization[];
	defaultOrganizationId: string;
};

/**
 * Starts a chat for the user. The user writes the message and reviews the
 * exact target. Only a confirmation sends it: first to the confirm endpoint,
 * then to the chat endpoint, both from the same frozen target.
 */
export const ForkDashboardGuideAction: React.FC<
	ForkDashboardGuideActionProps
> = ({ organizations, defaultOrganizationId }) => {
	const [organizationId, setOrganizationId] = useState(defaultOrganizationId);
	const [message, setMessage] = useState("");
	// The dialog keeps the last target while it closes, so it never shows empty.
	const [pending, setPending] = useState<Target>();
	const [isReviewing, setIsReviewing] = useState(false);
	// Set once the confirmation passed and the chat request went out.
	const [actionSent, setActionSent] = useState(false);
	// A render can lag a second click or Enter, so a ref holds the one send.
	const sending = useRef(false);
	const reviewRef = useRef<HTMLButtonElement>(null);
	const id = useId();
	const queryClient = useQueryClient();
	const action = useMutation({
		mutationFn: async (target: Target) => {
			await confirmForkDashboardGuideMutation().mutationFn({
				organizationId: target.organization.id,
				request: { guide_id: "start_chat" },
			});
			setActionSent(true);
			const mutation = createChat(queryClient);
			const chat = await mutation.mutationFn({
				organization_id: target.organization.id,
				content: [{ type: "text", text: target.message }],
				// Match the Agents page so the chat keeps browser-only tools.
				client_type: "ui",
			});
			mutation.onSuccess();
			return `/agents/${chat.id}`;
		},
		// A repeat could start a second chat, so only the user tries again.
		retry: false,
		onSettled: () => {
			sending.current = false;
			setIsReviewing(false);
		},
	});

	const organization = organizations.find((o) => o.id === organizationId);
	const trimmed = message.trim();
	const target: Target | undefined =
		organization && trimmed ? { organization, message: trimmed } : undefined;
	// A review holds only while its organization is still the selected one
	// and the user is still a member of it.
	const isReviewCurrent =
		pending !== undefined &&
		pending.organization.id === organizationId &&
		organization !== undefined;
	// Without a refusal from the server, the chat may exist although its
	// response was lost.
	const chatMayExist =
		action.isError &&
		actionSent &&
		!(
			isAxiosError(action.error) &&
			action.error.response &&
			action.error.response.status < 500
		);

	return (
		<form
			className="flex flex-col gap-2 border-0 border-t border-solid border-border pt-2"
			onSubmit={(event) => {
				event.preventDefault();
				if (target && !action.isPending) {
					action.reset();
					setActionSent(false);
					setPending(Object.freeze({ ...target }));
					setIsReviewing(true);
				}
			}}
		>
			<p className="m-0 font-semibold">Or let the guide do it</p>
			<Label id={`${id}-organization`}>Organization</Label>
			<RadioGroup
				aria-labelledby={`${id}-organization`}
				value={organizationId}
				onValueChange={(value) => {
					setOrganizationId(value);
					setIsReviewing(false);
				}}
			>
				{organizations.map((o) => (
					<div key={o.id} className="flex items-center gap-2">
						<RadioGroupItem id={`${id}-org-${o.id}`} value={o.id} />
						<Label htmlFor={`${id}-org-${o.id}`} className="font-normal">
							{uniqueLabel(o)}
						</Label>
					</div>
				))}
			</RadioGroup>
			<Label htmlFor={`${id}-message`}>Message</Label>
			<Textarea
				id={`${id}-message`}
				value={message}
				onChange={(event) => setMessage(event.target.value)}
			/>
			<Button
				ref={reviewRef}
				type="submit"
				size="sm"
				className="self-start"
				disabled={!target || action.isPending}
			>
				Review
			</Button>
			{action.isError && <ErrorAlert error={action.error} />}
			{chatMayExist && (
				<p className="m-0 text-content-secondary">
					The chat may have started anyway.{" "}
					<Link to="/agents" className="text-content-link">
						Check your chats
					</Link>{" "}
					before you try again.
				</p>
			)}
			{action.data && (
				<Link to={action.data} className="text-content-link">
					Open the chat
				</Link>
			)}
			<ConfirmDialog
				open={isReviewing && isReviewCurrent}
				title="Start this chat?"
				description={
					<dl className="m-0 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1">
						<dt>Organization</dt>
						<dd className="m-0 break-all text-content-primary">
							{pending && uniqueLabel(pending.organization)}
						</dd>
						<dt>Message</dt>
						<dd className="m-0 whitespace-pre-wrap break-all text-content-primary">
							{pending?.message}
						</dd>
					</dl>
				}
				hideCancel={false}
				confirmText="Confirm"
				confirmLoading={action.isPending}
				onConfirm={() => {
					if (isReviewing && isReviewCurrent && pending && !sending.current) {
						sending.current = true;
						action.mutate(pending);
					}
				}}
				onClose={() => {
					if (!action.isPending) {
						setIsReviewing(false);
					}
				}}
				onCloseAutoFocus={(event) => {
					event.preventDefault();
					reviewRef.current?.focus();
				}}
			/>
		</form>
	);
};
