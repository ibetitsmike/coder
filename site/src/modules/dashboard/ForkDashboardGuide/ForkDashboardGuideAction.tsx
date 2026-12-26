import { isAxiosError } from "axios";
import { Fragment, useId, useRef, useState } from "react";
import {
	type QueryClient,
	useMutation,
	useQuery,
	useQueryClient,
} from "react-query";
import { Link } from "react-router";
import { createChat, createMCPServerConfig } from "#/api/queries/chats";
import { confirmForkDashboardGuideMutation } from "#/api/queries/forkDashboardGuide";
import {
	richParameters,
	templates as templatesQuery,
	templateVersionExternalAuth,
} from "#/api/queries/templates";
import { createWorkspace } from "#/api/queries/workspaces";
import type {
	ForkDashboardGuideConfirmRequest,
	ForkDashboardGuideID,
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
import {
	AVAILABILITY_LABELS,
	buildCreateMCPServerConfigRequest,
	buildInitialMCPServerFormValues,
	slugify,
} from "#/pages/AISettingsPage/MCPServersPage/components/mcpServerFormLogic";
import { mcpServersPath } from "#/pages/AISettingsPage/MCPServersPage/organizationParam";

/** The server paths the guide adds, with their transport. The server accepts only these. */
const serverPaths = { "/mcp": "streamable_http", "/sse": "sse" } as const;
type ServerPath = keyof typeof serverPaths;
const isServerPath = (value: string): value is ServerPath =>
	Object.hasOwn(serverPaths, value);
/** The guide adds servers as the MCP form does by default: enabled, and off until a user opts in. */
const serverAvailability = "default_off";

/**
 * Returns the server URL of an origin and a fixed path, or undefined when the
 * origin holds anything but a scheme, host and port, which could be a secret.
 */
export const forkDashboardGuideServerURL = (
	origin: string,
	path: ServerPath,
): string | undefined => {
	const trimmed = origin.trim();
	if (/[?#]/.test(trimmed)) {
		return undefined;
	}
	let url: URL;
	try {
		url = new URL(trimmed);
	} catch {
		return undefined;
	}
	if (
		(url.protocol !== "http:" && url.protocol !== "https:") ||
		url.username ||
		url.password ||
		url.pathname !== "/"
	) {
		return undefined;
	}
	return `${url.origin}${path}`;
};

/** The slug of a server name, or of its host when the name has no ASCII letters or digits. */
const serverSlug = (name: string, url: string): string =>
	slugify(name) || slugify(new URL(url).hostname);

/** Names an organization or template by its unique name, with its display name when it has another one. */
const uniqueLabel = ({
	name,
	display_name,
}: Pick<Organization | Template, "name" | "display_name">): string =>
	display_name && display_name !== name ? `${display_name} (${name})` : name;

/** The exact target the user reviewed. The organization is part of it, so a confirmation never goes to an organization the user did not review. */
type Target = Readonly<
	{ organization: Organization } & (
		| { guideId: "start_chat"; message: string }
		| { guideId: "create_workspace"; template: Template; name: string }
		| {
				guideId: "add_mcp_server";
				name: string;
				slug: string;
				url: string;
				path: ServerPath;
		  }
	)
>;

const confirmRequest = (target: Target): ForkDashboardGuideConfirmRequest => {
	switch (target.guideId) {
		case "start_chat":
			return { guide_id: target.guideId };
		case "create_workspace":
			return {
				guide_id: target.guideId,
				template_id: target.template.id,
				name: target.name,
			};
		case "add_mcp_server":
			return { guide_id: target.guideId, name: target.name, url: target.url };
	}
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
	if (target.guideId === "add_mcp_server") {
		const mutation = createMCPServerConfig(queryClient, target.organization.id);
		await mutation.mutationFn(
			buildCreateMCPServerConfigRequest({
				...buildInitialMCPServerFormValues(),
				displayName: target.name,
				slug: target.slug,
				url: target.url,
				transport: serverPaths[target.path],
				availability: serverAvailability,
				enabled: true,
			}),
		);
		await mutation.onSuccess();
		return mcpServersPath(target.organization);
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
	switch (target.guideId) {
		case "start_chat":
			return ["Start this chat?", [organization, ["Message", target.message]]];
		case "create_workspace":
			return [
				"Create this workspace?",
				[
					organization,
					["Template", uniqueLabel(target.template)],
					["Workspace name", target.name],
				],
			];
		case "add_mcp_server":
			return [
				"Add this MCP server?",
				[
					organization,
					["Server name", target.name],
					["Slug", target.slug],
					["URL", target.url],
					["Transport", serverPaths[target.path]],
					["Authentication", "None"],
					["Enabled", "Yes"],
					[
						"Availability",
						`${AVAILABILITY_LABELS[serverAvailability]}: users must opt in`,
					],
				],
			];
	}
};

/** What the panel says after the action, and where it checks a lost one. */
const results = {
	start_chat: {
		done: "Open the chat",
		lost: "The chat may have started anyway.",
		list: () => "/agents",
		check: "Check your chats",
		after: " before you try again.",
	},
	create_workspace: {
		done: "Open the workspace",
		lost: "The workspace may exist anyway.",
		list: () => "/workspaces",
		check: "Check your workspaces",
		// Workspace names are unique per owner, so a repeat can't make a second one.
		after: ". Trying again with the same name can't create a second one.",
	},
	add_mcp_server: {
		done: "Open MCP servers",
		lost: "The MCP server may have been added anyway.",
		list: mcpServersPath,
		check: "Check the MCP servers",
		// The slug comes from the name and is unique per organization.
		after: ". Trying again with the same name can't add a second one.",
	},
} as const;

type ForkDashboardGuideActionProps = {
	guideId: ForkDashboardGuideID;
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
	const [origin, setOrigin] = useState("");
	const [path, setPath] = useState<ServerPath>("/mcp");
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
		if (guideId === "add_mcp_server") {
			const url = forkDashboardGuideServerURL(origin, path);
			return url
				? {
						organization,
						guideId,
						name: trimmed,
						slug: serverSlug(trimmed, url),
						url,
						path,
					}
				: undefined;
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
			{guideId === "start_chat" && (
				<>
					<Label htmlFor={`${id}-message`}>Message</Label>
					<Textarea
						id={`${id}-message`}
						value={message}
						onChange={(event) => setMessage(event.target.value)}
					/>
				</>
			)}
			{guideId === "create_workspace" && (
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
			{guideId === "add_mcp_server" && (
				<>
					<Label htmlFor={`${id}-name`}>Server name</Label>
					<Input
						id={`${id}-name`}
						value={name}
						onChange={(event) => setName(event.target.value)}
					/>
					<Label htmlFor={`${id}-origin`}>Server origin</Label>
					<Input
						id={`${id}-origin`}
						placeholder="https://mcp.example.com"
						aria-describedby={`${id}-origin-help`}
						value={origin}
						onChange={(event) => setOrigin(event.target.value)}
					/>
					<p id={`${id}-origin-help`} className="m-0 text-content-secondary">
						Only a scheme, host and port, without credentials, path, query or
						fragment. The guide adds the server without authentication. Add
						other servers on the MCP servers page.
					</p>
					<Label id={`${id}-path`}>Path</Label>
					<RadioGroup
						aria-labelledby={`${id}-path`}
						value={path}
						onValueChange={(value) => {
							if (isServerPath(value)) {
								setPath(value);
							}
						}}
					>
						{Object.entries(serverPaths).map(([value, transport]) => (
							<div key={value} className="flex items-center gap-2">
								<RadioGroupItem id={`${id}-path-${value}`} value={value} />
								<Label htmlFor={`${id}-path-${value}`} className="font-normal">
									{value} ({transport})
								</Label>
							</div>
						))}
					</RadioGroup>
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
					<Link
						to={pending ? result.list(pending.organization) : "/"}
						className="text-content-link"
					>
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
