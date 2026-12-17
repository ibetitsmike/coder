-- name: InsertChatWorkspaceAttachmentRequest :one
-- A replayed tool call inserts nothing and returns no row; the caller then
-- reads the stored request.
INSERT INTO chat_workspace_attachment_requests (
    chat_id, tool_call_id, workspace_id, workspace_owner_id, workspace_owner_username,
    workspace_name, template_name, confirmation_required, status, last_user_message_id, decided_at
) VALUES (
    @chat_id, @tool_call_id, @workspace_id, @workspace_owner_id, @workspace_owner_username,
    @workspace_name, @template_name, @confirmation_required, @status, @last_user_message_id, sqlc.narg('decided_at')
)
ON CONFLICT (chat_id, tool_call_id) DO NOTHING
RETURNING *;

-- name: GetChatWorkspaceAttachmentRequest :one
SELECT * FROM chat_workspace_attachment_requests
WHERE chat_id = @chat_id::uuid AND tool_call_id = @tool_call_id::text;

-- name: ListChatWorkspaceAttachmentRequests :many
SELECT * FROM chat_workspace_attachment_requests
WHERE chat_id = @chat_id::uuid
ORDER BY created_at, tool_call_id;

-- name: SupersedePendingChatWorkspaceAttachmentRequests :exec
UPDATE chat_workspace_attachment_requests
SET status = 'superseded', decided_at = now()
WHERE chat_id = @chat_id::uuid AND status = 'pending';

-- name: DecideChatWorkspaceAttachmentRequest :one
-- Only a pending request changes, so two answers cannot both win.
UPDATE chat_workspace_attachment_requests
SET status = @status, decided_at = now()
WHERE chat_id = @chat_id::uuid AND tool_call_id = @tool_call_id::text AND status = 'pending'
RETURNING *;
