import { useId, useRef, useState } from "react";
import {
	type QueryClient,
	useMutation,
	useQuery,
	useQueryClient,
} from "react-query";
import { Link } from "react-router";
import { createChat, createMCPServerConfig } from "#/api/queries/chats";
import { confirmForkDashboardGuideMutation } from "#/api/queries/forkDashboardGuide";
import { templates as templatesQuery } from "#/api/queries/templates";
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

/** Names an organization or template by its unique name, with its display name when it has another one. */
const uniqueLabel = ({
	name,
	display_name,
}: Pick<Organization | Template, "name" | "display_name">): string =>
	display_name && display_name !== name ? `${display_name} (${name})` : name;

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

/** The organization is part of every target, so a confirmation never goes to an organization the user did not review. */
type Target = { organization: Organization } & (
	| {
			guideId: "create_workspace";
			templateId: string;
			templateName: string;
			name: string;
	  }
	| { guideId: "start_chat"; message: string }
	| {
			guideId: "add_mcp_server";
			name: string;
			slug: string;
			url: string;
			path: ServerPath;
	  }
);

/** The slug of a server name, or of its host when the name has no ASCII letters or digits. */
const serverSlug = (name: string, url: string): string =>
	slugify(name) || slugify(new URL(url).hostname);

const confirmRequest = (target: Target): ForkDashboardGuideConfirmRequest => {
	switch (target.guideId) {
		case "create_workspace":
			return {
				guide_id: target.guideId,
				template_id: target.templateId,
				name: target.name,
			};
		case "start_chat":
			return { guide_id: target.guideId };
		case "add_mcp_server":
			return { guide_id: target.guideId, name: target.name, url: target.url };
	}
};

/**
 * Takes the action through the mutation the dashboard uses for it. Its
 * endpoint checks permissions again and audits it, and its success refreshes
 * the lists that show the new resource.
 */
const takeAction = async (
	queryClient: QueryClient,
	target: Target,
): Promise<{ href: string; label: string }> => {
	switch (target.guideId) {
		case "create_workspace": {
			const mutation = createWorkspace(queryClient);
			const workspace = await mutation.mutationFn({
				userId: "me",
				template_id: target.templateId,
				name: target.name,
			});
			await mutation.onSuccess();
			return {
				href: `/@${workspace.owner_name}/${workspace.name}`,
				label: "Open the workspace",
			};
		}
		case "start_chat": {
			const mutation = createChat(queryClient);
			const chat = await mutation.mutationFn({
				organization_id: target.organization.id,
				content: [{ type: "text", text: target.message }],
				// Match the Agents page so the chat keeps browser-only tools.
				client_type: "ui",
			});
			mutation.onSuccess();
			return { href: `/agents/${chat.id}`, label: "Open the chat" };
		}
		case "add_mcp_server": {
			const mutation = createMCPServerConfig(
				queryClient,
				target.organization.id,
			);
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
			return {
				href: mcpServersPath(target.organization),
				label: "Open MCP servers",
			};
		}
	}
};

const describeTarget = (target: Target): [string, [string, string][]] => {
	const organization: [string, string] = [
		"Organization",
		uniqueLabel(target.organization),
	];
	switch (target.guideId) {
		case "create_workspace":
			return [
				"Create this workspace?",
				[
					organization,
					["Template", target.templateName],
					["Workspace name", target.name],
				],
			];
		case "start_chat":
			return ["Start this chat?", [organization, ["Message", target.message]]];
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

type ForkDashboardGuideActionProps = {
	guideId: ForkDashboardGuideID;
	/** The organizations the user is a member of. */
	organizations: readonly Organization[];
	defaultOrganizationId: string;
};

/**
 * Takes a guide's action for the user. The user reviews the exact target, and
 * only a confirmation sends it: first to the confirm endpoint, then to the
 * action's own endpoint, with the same snapshot.
 */
export const ForkDashboardGuideAction: React.FC<
	ForkDashboardGuideActionProps
> = ({ guideId, organizations, defaultOrganizationId }) => {
	const [organizationId, setOrganizationId] = useState(defaultOrganizationId);
	const [templateId, setTemplateId] = useState("");
	const [name, setName] = useState("");
	const [message, setMessage] = useState("");
	const [origin, setOrigin] = useState("");
	const [path, setPath] = useState<ServerPath>("/mcp");
	// The dialog keeps the last target while it closes, so it never shows empty.
	const [pending, setPending] = useState<Readonly<Target>>();
	const [isReviewing, setIsReviewing] = useState(false);
	const reviewRef = useRef<HTMLButtonElement>(null);
	const id = useId();
	const queryClient = useQueryClient();
	const templates = useQuery({
		...templatesQuery({
			q: `organization:${organizationId} deprecated:false`,
		}),
		enabled: guideId === "create_workspace",
	});
	const action = useMutation({
		mutationFn: async (target: Target) => {
			await confirmForkDashboardGuideMutation().mutationFn({
				organizationId: target.organization.id,
				request: confirmRequest(target),
			});
			return takeAction(queryClient, target);
		},
		onSettled: () => setIsReviewing(false),
	});

	const organization = organizations.find((o) => o.id === organizationId);
	const serverURL = forkDashboardGuideServerURL(origin, path);
	const template = templates.data?.find(
		(t) => t.id === templateId && t.organization_id === organizationId,
	);
	const trimmedName = name.trim();
	const target = ((): Target | undefined => {
		if (!organization) {
			return undefined;
		}
		const scope = { organization };
		switch (guideId) {
			case "create_workspace":
				return template && trimmedName
					? {
							...scope,
							guideId,
							templateId: template.id,
							templateName: uniqueLabel(template),
							name: trimmedName,
						}
					: undefined;
			case "start_chat":
				return message.trim()
					? { ...scope, guideId, message: message.trim() }
					: undefined;
			case "add_mcp_server":
				return trimmedName && serverURL
					? {
							...scope,
							guideId,
							name: trimmedName,
							slug: serverSlug(trimmedName, serverURL),
							url: serverURL,
							path,
						}
					: undefined;
		}
	})();
	// A review holds only while its organization is still the selected one
	// and the user is still a member of it.
	const isReviewCurrent =
		pending !== undefined &&
		pending.organization.id === organizationId &&
		organization !== undefined;
	const [title, rows] = pending ? describeTarget(pending) : ["", []];

	return (
		<form
			className="flex flex-col gap-2 border-0 border-t border-solid border-border pt-2"
			onSubmit={(event) => {
				event.preventDefault();
				if (target) {
					action.reset();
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
					action.reset();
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
			{guideId === "create_workspace" && (
				<>
					<Label id={`${id}-template`}>Template</Label>
					<RadioGroup
						aria-labelledby={`${id}-template`}
						value={templateId}
						onValueChange={setTemplateId}
					>
						{templates.data?.map((t) => (
							<div key={t.id} className="flex items-center gap-2">
								<RadioGroupItem id={`${id}-${t.id}`} value={t.id} />
								<Label htmlFor={`${id}-${t.id}`} className="font-normal">
									{uniqueLabel(t)}
								</Label>
							</div>
						))}
					</RadioGroup>
					{templates.isLoading && (
						<p className="m-0 text-xs text-content-secondary">
							Loading templates...
						</p>
					)}
					{templates.data?.length === 0 && (
						<p className="m-0 text-xs text-content-secondary">
							No templates you can use in this organization. Ask a template
							admin to create one or to give you access.
						</p>
					)}
					{templates.isError && <ErrorAlert error={templates.error} />}
				</>
			)}
			{guideId !== "start_chat" && (
				<>
					<Label htmlFor={`${id}-name`}>
						{guideId === "create_workspace"
							? "New workspace name"
							: "Server name"}
					</Label>
					<Input
						id={`${id}-name`}
						value={name}
						onChange={(event) => setName(event.target.value)}
					/>
				</>
			)}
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
			{guideId === "add_mcp_server" && (
				<>
					<Label htmlFor={`${id}-origin`}>Server origin</Label>
					<Input
						id={`${id}-origin`}
						placeholder="https://mcp.example.com"
						aria-describedby={`${id}-origin-help`}
						value={origin}
						onChange={(event) => setOrigin(event.target.value)}
					/>
					<p
						id={`${id}-origin-help`}
						className="m-0 text-xs text-content-secondary"
					>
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
								<RadioGroupItem id={`${id}-${value}`} value={value} />
								<Label htmlFor={`${id}-${value}`} className="font-normal">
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
			{action.data && (
				<Link to={action.data.href} className="text-content-link">
					{action.data.label}
				</Link>
			)}
			<ConfirmDialog
				open={isReviewing && isReviewCurrent}
				title={title}
				description={
					<dl className="m-0 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1">
						{rows.map(([term, value]) => (
							<div key={term} className="contents">
								<dt>{term}</dt>
								<dd className="m-0 whitespace-pre-wrap break-all text-content-primary">
									{value}
								</dd>
							</div>
						))}
					</dl>
				}
				hideCancel={false}
				confirmText="Confirm"
				confirmLoading={action.isPending}
				onConfirm={() => {
					if (isReviewing && isReviewCurrent && pending && !action.isPending) {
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
