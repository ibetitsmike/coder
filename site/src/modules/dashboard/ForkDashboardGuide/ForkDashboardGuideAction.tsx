import { useId, useRef, useState } from "react";
import { useMutation, useQuery } from "react-query";
import { Link } from "react-router";
import { API } from "#/api/api";
import { forkDashboardGuideApi } from "#/api/forkDashboardGuide";
import type {
	ForkDashboardGuideConfirmRequest,
	ForkDashboardGuideID,
} from "#/api/typesGenerated";
import { ErrorAlert } from "#/components/Alert/ErrorAlert";
import { Button } from "#/components/Button/Button";
import { ConfirmDialog } from "#/components/Dialog/ConfirmDialog/ConfirmDialog";
import { Input } from "#/components/Input/Input";
import { Label } from "#/components/Label/Label";
import { RadioGroup, RadioGroupItem } from "#/components/RadioGroup/RadioGroup";
import { Textarea } from "#/components/Textarea/Textarea";
import {
	buildCreateMCPServerConfigRequest,
	buildInitialMCPServerFormValues,
	slugify,
} from "#/pages/AISettingsPage/MCPServersPage/components/mcpServerFormLogic";

/** The server paths the guide adds, with their transport. The server accepts only these. */
const serverPaths = { "/mcp": "streamable_http", "/sse": "sse" } as const;
type ServerPath = keyof typeof serverPaths;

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

type Target =
	| {
			guideId: "create_workspace";
			templateId: string;
			templateName: string;
			name: string;
	  }
	| { guideId: "start_chat"; message: string }
	| { guideId: "add_mcp_server"; name: string; url: string; path: ServerPath };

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

/** Takes the action through the endpoint the dashboard uses for it, which checks permissions again and audits it. */
const takeAction = async (
	organizationId: string,
	target: Target,
): Promise<{ href: string; label: string }> => {
	switch (target.guideId) {
		case "create_workspace": {
			const workspace = await API.createWorkspace("me", {
				template_id: target.templateId,
				name: target.name,
			});
			return {
				href: `/@${workspace.owner_name}/${workspace.name}`,
				label: "Open the workspace",
			};
		}
		case "start_chat": {
			const chat = await API.experimental.createChat({
				organization_id: organizationId,
				content: [{ type: "text", text: target.message }],
			});
			return { href: `/agents/${chat.id}`, label: "Open the chat" };
		}
		case "add_mcp_server":
			await API.experimental.createMCPServerConfig(
				organizationId,
				buildCreateMCPServerConfigRequest({
					...buildInitialMCPServerFormValues(),
					displayName: target.name,
					slug: slugify(target.name),
					url: target.url,
					transport: serverPaths[target.path],
				}),
			);
			return { href: "/ai/settings/mcp-servers", label: "Open MCP servers" };
	}
};

const describeTarget = (target: Target): [string, [string, string][]] => {
	switch (target.guideId) {
		case "create_workspace":
			return [
				"Create this workspace?",
				[
					["Template", target.templateName],
					["Workspace name", target.name],
				],
			];
		case "start_chat":
			return ["Start this chat?", [["Message", target.message]]];
		case "add_mcp_server":
			return [
				"Add this MCP server?",
				[
					["Server name", target.name],
					["URL", target.url],
					["Transport", serverPaths[target.path]],
					["Authentication", "None"],
				],
			];
	}
};

type ForkDashboardGuideActionProps = {
	guideId: ForkDashboardGuideID;
	organizationId: string;
};

/**
 * Takes a guide's action for the user. The user reviews the exact target, and
 * only a confirmation sends it: first to the confirm endpoint, then to the
 * action's own endpoint, with the same snapshot.
 */
export const ForkDashboardGuideAction: React.FC<
	ForkDashboardGuideActionProps
> = ({ guideId, organizationId }) => {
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
	const templates = useQuery({
		queryKey: ["forkDashboardGuide", "templates", organizationId],
		queryFn: () => API.getTemplatesByOrganization(organizationId),
		enabled: guideId === "create_workspace",
	});
	const action = useMutation({
		mutationFn: async (target: Target) => {
			await forkDashboardGuideApi.confirm(
				organizationId,
				confirmRequest(target),
			);
			return takeAction(organizationId, target);
		},
		onSettled: () => setIsReviewing(false),
	});

	const serverURL = forkDashboardGuideServerURL(origin, path);
	const template = templates.data?.find((t) => t.id === templateId);
	const trimmedName = name.trim();
	const target = ((): Target | undefined => {
		switch (guideId) {
			case "create_workspace":
				return template && trimmedName
					? {
							guideId,
							templateId: template.id,
							templateName: template.display_name || template.name,
							name: trimmedName,
						}
					: undefined;
			case "start_chat":
				return message.trim()
					? { guideId, message: message.trim() }
					: undefined;
			case "add_mcp_server":
				return trimmedName && serverURL
					? { guideId, name: trimmedName, url: serverURL, path }
					: undefined;
		}
	})();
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
									{t.display_name || t.name}
								</Label>
							</div>
						))}
					</RadioGroup>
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
						onValueChange={(value) => setPath(value as ServerPath)}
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
				open={isReviewing}
				title={title}
				description={
					<dl className="m-0 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1">
						{rows.map(([term, value]) => (
							<div key={term} className="contents">
								<dt>{term}</dt>
								<dd className="m-0 break-all text-content-primary">{value}</dd>
							</div>
						))}
					</dl>
				}
				hideCancel={false}
				confirmText="Confirm"
				confirmLoading={action.isPending}
				onConfirm={() => {
					if (isReviewing && pending && !action.isPending) {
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
