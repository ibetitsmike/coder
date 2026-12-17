-- name: InsertChatWorkspaceAttachmentRequest :one
-- A replayed tool call inserts nothing and returns no row; the caller then
-- reads the stored request.
INSERT INTO chat_workspace_attachment_requests (
    chat_id, organization_id, tool_call_id, workspace_id, workspace_owner_id, workspace_owner_username,
    workspace_name, template_name, confirmation_required, status, last_user_message_id, decided_at
) VALUES (
    @chat_id, @organization_id, @tool_call_id, @workspace_id, @workspace_owner_id, @workspace_owner_username,
    @workspace_name, @template_name, @confirmation_required, @status, @last_user_message_id, sqlc.narg('decided_at')
)
ON CONFLICT (chat_id, tool_call_id) DO NOTHING
RETURNING *;

-- name: GetChatWorkspaceAttachmentRequest :one
SELECT * FROM chat_workspace_attachment_requests
WHERE organization_id = @organization_id::uuid AND chat_id = @chat_id::uuid AND tool_call_id = @tool_call_id::text;

-- name: ListChatWorkspaceAttachmentRequests :many
SELECT * FROM chat_workspace_attachment_requests
WHERE organization_id = @organization_id::uuid AND chat_id = @chat_id::uuid
ORDER BY created_at, tool_call_id;

-- name: SupersedePendingChatWorkspaceAttachmentRequests :exec
UPDATE chat_workspace_attachment_requests
SET status = 'superseded', decided_at = now()
WHERE organization_id = @organization_id::uuid AND chat_id = @chat_id::uuid AND status = 'pending';

-- name: GetLastAuthoredChatUserMessageID :one
-- The newest user message a person wrote, or 0. Messages the system adds as
-- the user role, such as attachment outcomes and hook context, have no
-- author and do not count.
SELECT COALESCE(MAX(id), 0)::bigint AS id FROM chat_messages
WHERE chat_id = @chat_id::uuid AND role = 'user' AND created_by IS NOT NULL AND deleted = false;

-- name: DecideChatWorkspaceAttachmentRequest :one
-- Only a pending request changes, so two answers cannot both win.
UPDATE chat_workspace_attachment_requests
SET status = @status, decided_at = now()
WHERE organization_id = @organization_id::uuid AND chat_id = @chat_id::uuid AND tool_call_id = @tool_call_id::text AND status = 'pending'
RETURNING *;
