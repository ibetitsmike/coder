import type {
	AuthorizationRequest,
	Chat,
	ForkChatWorkspaceAttachmentRequest,
	ForkMemberWorkspaceReuseConfirmation,
	ForkOrganizationWorkspaceReusePolicy,
} from "#/api/typesGenerated";
import { MockChat } from "./chatEntities";

export const MockForkWorkspaceAttachmentChat: Chat = {
	...MockChat,
	id: "11111111-1111-4111-8111-111111111111",
	status: "waiting",
};

/** The update check that gates answering a request in this chat. */
export const MockForkWorkspaceAttachmentChatUpdateCheck: AuthorizationRequest =
	{
		checks: {
			canUpdateChat: {
				object: {
					resource_type: "chat",
					owner_id: MockForkWorkspaceAttachmentChat.owner_id,
					organization_id: MockForkWorkspaceAttachmentChat.organization_id,
				},
				action: "update",
			},
		},
	};

/** A stored request to attach alice/dev, waiting for the chat owner. */
export const MockForkWorkspaceAttachmentRequest: ForkChatWorkspaceAttachmentRequest =
	{
		tool_call_id: "call-attach-1",
		organization_id: MockForkWorkspaceAttachmentChat.organization_id,
		workspace_id: "22222222-2222-4222-8222-222222222222",
		workspace_owner_username: "alice",
		workspace_name: "dev",
		template_name: "docker",
		confirmation_required: true,
		status: "pending",
		created_at: "2024-01-01T00:00:00Z",
	};

/** The request_workspace_attachment result for {@link MockForkWorkspaceAttachmentRequest}. */
export const MockForkWorkspaceAttachmentResult = {
	status: "pending",
	async: true,
	confirmation_required: true,
	workspace: {
		id: MockForkWorkspaceAttachmentRequest.workspace_id,
		name: MockForkWorkspaceAttachmentRequest.workspace_name,
		owner_username: MockForkWorkspaceAttachmentRequest.workspace_owner_username,
		template_name: MockForkWorkspaceAttachmentRequest.template_name,
		status: "running",
	},
	next_step: "Wait for the user.",
};

/** An organization that leaves confirmation to each member. */
export const MockForkWorkspaceReusePolicy: ForkOrganizationWorkspaceReusePolicy =
	{ require_confirmation: false };

/** An organization that mandates confirmation. */
export const MockForkWorkspaceReuseMandatedPolicy: ForkOrganizationWorkspaceReusePolicy =
	{ require_confirmation: true };

/** A member who asks before attaching, the default. */
export const MockForkWorkspaceReuseConfirmation: ForkMemberWorkspaceReuseConfirmation =
	{ skip_requested: false, mandated: false, require_confirmation: true };

/** A member who turned confirmation off. */
export const MockForkWorkspaceReuseOptedOutConfirmation: ForkMemberWorkspaceReuseConfirmation =
	{ skip_requested: true, mandated: false, require_confirmation: false };

/** A member who turned confirmation off in an organization that mandates it. */
export const MockForkWorkspaceReuseMandatedConfirmation: ForkMemberWorkspaceReuseConfirmation =
	{ skip_requested: true, mandated: true, require_confirmation: true };
