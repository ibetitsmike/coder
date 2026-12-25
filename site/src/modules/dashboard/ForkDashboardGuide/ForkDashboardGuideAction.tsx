import { isAxiosError } from "axios";
import { Fragment, useId, useRef, useState } from "react";
import {
	type QueryClient,
	useMutation,
	useQuery,
	useQueryClient,
} from "react-query";
import { Link } from "react-router";
import { createChat } from "#/api/queries/chats";
import { confirmForkDashboardGuideMutation } from "#/api/queries/forkDashboardGuide";
import {
	richParameters,
	templates as templatesQuery,
	templateVersionExternalAuth,
} from "#/api/queries/templates";
import { createWorkspace } from "#/api/queries/workspaces";
import type {
	ForkDashboardGuideConfirmRequest,
	Organization,
	Template,
} from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { Button } from "#/components/Button/Button";
import { ConfirmDialog } from "#/components/Dialog/ConfirmDialog/ConfirmDialog";
import { Input } from "#/components/Input/Input";
import { Label } from "#/components/Label/Label";
import { RadioGroup, RadioGroupItem } from "#/components/RadioGroup/RadioGroup";
import { Textarea } from "#/components/Textarea/Textarea";
import { linkToTemplate, useLinks } from "#/modules/navigation";

/** Names an organization or template by its unique name, with its display name when it has another one. */
const uniqueLabel = ({
	name,
	display_name,
}: Pick<Organization | Template, "name" | "display_name">): string =>
	display_name && display_name !== name ? `${display_name} (${name})` : name;

/** The guides whose action the panel can take. */
type ForkDashboardGuideActionID = "start_chat" | "create_workspace";

/** The exact target the user reviewed. The organization is part of it, so a confirmation never goes to an organization the user did not review. */
type Target = Readonly<
	{ organization: Organization } & (
		| { guideId: "start_chat"; message: string }
		| { guideId: "create_workspace"; template: Template; name: string }
	)
>;

const confirmRequest = (target: Target): ForkDashboardGuideConfirmRequest =>
	target.guideId === "start_chat"
		? { guide_id: target.guideId }
		: {
				guide_id: target.guideId,
				template_id: target.template.id,
				name: target.name,
			};

/** Takes the action through the mutation the dashboard uses for it, and returns the link to its result. */
const takeAction = async (
	queryClient: QueryClient,
	target: Target,
): Promise<string> => {
	if (target.guideId === "start_chat") {
		const mutation = createChat(queryClient);
		const chat = await mutation.mutationFn({
			organization_id: target.organization.id,
			content: [{ type: "text", text: target.message }],
			// Match the Agents page so the chat keeps browser-only tools.
			client_type: "ui",
		});
		mutation.onSuccess();
		return `/agents/${chat.id}`;
	}
	const mutation = createWorkspace(queryClient);
	const workspace = await mutation.mutationFn({
		userId: "me",
		template_id: target.template.id,
		name: target.name,
	});
	await mutation.onSuccess();
	return `/@${workspace.owner_name}/${workspace.name}`;
};

const describeTarget = (target: Target): [string, [string, string][]] => {
	const organization: [string, string] = [
		"Organization",
		uniqueLabel(target.organization),
	];
	return target.guideId === "start_chat"
		? ["Start this chat?", [organization, ["Message", target.message]]]
		: [
				"Create this workspace?",
				[
					organization,
					["Template", uniqueLabel(target.template)],
					["Workspace name", target.name],
				],
			];
};

/** What the panel says after the action, and where it checks a lost one. */
const results = {
	start_chat: {
		done: "Open the chat",
		lost: "The chat may have started anyway.",
		list: "/agents",
		check: "Check your chats",
		after: " before you try again.",
	},
	create_workspace: {
		done: "Open the workspace",
		lost: "The workspace may exist anyway.",
		list: "/workspaces",
		check: "Check your workspaces",
		// Workspace names are unique per owner, so a repeat can't make a second one.
		after: ". Trying again with the same name can't create a second one.",
	},
} as const;

type ForkDashboardGuideActionProps = {
	guideId: ForkDashboardGuideActionID;
	/** The organizations the user is a member of. */
	organizations: readonly Organization[];
	defaultOrganizationId: string;
};

/**
 * Takes a guide's action for the user. The user fills in and reviews the
 * exact target. Only a confirmation sends it: first to the confirm endpoint,
 * then to the action's own endpoint, both from the same frozen target.
 */
export const ForkDashboardGuideAction: React.FC<
	ForkDashboardGuideActionProps
> = ({ guideId, organizations, defaultOrganizationId }) => {
	const [organizationId, setOrganizationId] = useState(defaultOrganizationId);
	const [message, setMessage] = useState("");
	const [templateId, setTemplateId] = useState("");
	const [name, setName] = useState("");
	// The dialog keeps the last target while it closes, so it never shows empty.
	const [pending, setPending] = useState<Target>();
	const [isReviewing, setIsReviewing] = useState(false);
	// Set once the confirmation passed and the action request went out.
	const [actionSent, setActionSent] = useState(false);
	// A render can lag a second click or Enter, so a ref holds the one send.
	const sending = useRef(false);
	const reviewRef = useRef<HTMLButtonElement>(null);
	const id = useId();
	const getLink = useLinks();
	const queryClient = useQueryClient();
	const templates = useQuery({
		...templatesQuery({
			q: `organization:${organizationId} deprecated:false`,
		}),
		enabled: guideId === "create_workspace",
	});
	// Only a template of the selected organization can be the target.
	const usable = templates.data?.filter(
		(t) => t.organization_id === organizationId,
	);
	const template = usable?.find((t) => t.id === templateId);
	const versionId = template?.active_version_id ?? "";
	const parameters = useQuery({
		...richParameters(versionId),
		enabled: Boolean(template),
	});
	const externalAuth = useQuery({
		...templateVersionExternalAuth(versionId),
		enabled: Boolean(template),
	});
	// The panel sends no parameter values and no external auth, so such a
	// template belongs on its own create page.
	const needsCreatePage =
		parameters.isError ||
		externalAuth.isError ||
		Boolean(parameters.data?.some((p) => p.required)) ||
		Boolean(externalAuth.data?.some((p) => !p.optional && !p.authenticated));
	const action = useMutation({
		mutationFn: async (target: Target) => {
			await confirmForkDashboardGuideMutation().mutationFn({
				organizationId: target.organization.id,
				request: confirmRequest(target),
			});
			setActionSent(true);
			return takeAction(queryClient, target);
		},
		// A repeat could take the action twice, so only the user tries again.
		retry: false,
		onSettled: () => {
			sending.current = false;
			setIsReviewing(false);
		},
	});

	const organization = organizations.find((o) => o.id === organizationId);
	const trimmed = (guideId === "start_chat" ? message : name).trim();
	const target = ((): Target | undefined => {
		if (!organization || !trimmed) {
			return undefined;
		}
		if (guideId === "start_chat") {
			return { organization, guideId, message: trimmed };
		}
		if (
			!template ||
			needsCreatePage ||
			!parameters.isSuccess ||
			!externalAuth.isSuccess
		) {
			return undefined;
		}
		return { organization, guideId, template, name: trimmed };
	})();
	// A review holds only while its organization is still the selected one
	// and the user is still a member of it.
	const isReviewCurrent =
		pending !== undefined &&
		pending.organization.id === organizationId &&
		organization !== undefined;
	// Without a refusal from the server, the action may have run although
	// its response was lost.
	const mayExist =
		action.isError &&
		actionSent &&
		!(
			isAxiosError(action.error) &&
			action.error.response &&
			action.error.response.status < 500
		);
	const result = results[guideId];
	const [title, rows] = pending ? describeTarget(pending) : ["", []];
	// A template the panel can't use, or a creation the server refused,
	// leads to the template's own create page.
	const pageTemplate = needsCreatePage
		? template
		: action.isError &&
				actionSent &&
				!mayExist &&
				pending?.guideId === "create_workspace"
			? pending.template
			: undefined;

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
					setTemplateId("");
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
			{guideId === "start_chat" ? (
				<>
					<Label htmlFor={`${id}-message`}>Message</Label>
					<Textarea
						id={`${id}-message`}
						value={message}
						onChange={(event) => setMessage(event.target.value)}
					/>
				</>
			) : (
				<>
					<Label id={`${id}-template`}>Template</Label>
					<RadioGroup
						aria-labelledby={`${id}-template`}
						value={templateId}
						onValueChange={setTemplateId}
					>
						{usable?.map((t) => (
							<div key={t.id} className="flex items-center gap-2">
								<RadioGroupItem id={`${id}-tpl-${t.id}`} value={t.id} />
								<Label htmlFor={`${id}-tpl-${t.id}`} className="font-normal">
									{uniqueLabel(t)}
								</Label>
							</div>
						))}
					</RadioGroup>
					{templates.isLoading && (
						<p className="m-0 text-content-secondary">Loading templates...</p>
					)}
					{(parameters.isLoading || externalAuth.isLoading) && (
						<p className="m-0 text-content-secondary">
							Checking the template...
						</p>
					)}
					{usable?.length === 0 && (
						<p className="m-0 text-content-secondary">
							No templates you can use in this organization.
						</p>
					)}
					{templates.isError && <ErrorAlert error={templates.error} />}
					{parameters.isError && <ErrorAlert error={parameters.error} />}
					{externalAuth.isError && <ErrorAlert error={externalAuth.error} />}
					<Label htmlFor={`${id}-name`}>Workspace name</Label>
					<Input
						id={`${id}-name`}
						value={name}
						onChange={(event) => setName(event.target.value)}
					/>
				</>
			)}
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
			{pageTemplate && (
				<p className="m-0 text-content-secondary">
					The panel sends no parameters and no external authentication.{" "}
					<Link
						to={`${getLink(linkToTemplate(pageTemplate.organization_name, pageTemplate.name))}/workspace`}
						className="text-content-link"
					>
						Use the template's create page
					</Link>
					.
				</p>
			)}
			{mayExist && (
				<p className="m-0 text-content-secondary">
					{result.lost}{" "}
					<Link to={result.list} className="text-content-link">
						{result.check}
					</Link>
					{result.after}
				</p>
			)}
			{action.data && (
				<Link to={action.data} className="text-content-link">
					{result.done}
				</Link>
			)}
			<ConfirmDialog
				open={isReviewing && isReviewCurrent}
				title={title}
				description={
					<dl className="m-0 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1">
						{rows.map(([term, value]) => (
							<Fragment key={term}>
								<dt>{term}</dt>
								<dd className="m-0 whitespace-pre-wrap break-all text-content-primary">
									{value}
								</dd>
							</Fragment>
						))}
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
