-- InsertChatClientPendingCall records the pending client control action of
-- an assistant message. It inserts only for an assistant message of the
-- chat that is not deleted. It never overwrites: it returns no row when the
-- message holds a pending row already or does not qualify, and the caller
-- reads the row back to tell a retry from a conflict.
-- name: InsertChatClientPendingCall :one
INSERT INTO chat_client_pending_calls (
    chat_id, assistant_message_id, provider_call_id, tool_name, args,
    args_key_id, original_input_digest, created_at
)
SELECT
    c.id, m.id, @provider_call_id::text, @tool_name::text, @args::text,
    sqlc.narg('args_key_id')::text, @original_input_digest::bytea, @now::timestamptz
FROM chats c
JOIN chat_messages m ON m.chat_id = c.id
WHERE c.id = @chat_id::uuid
    AND m.id = @assistant_message_id::bigint
    AND m.role = 'assistant'
    AND NOT m.deleted
ON CONFLICT DO NOTHING
RETURNING *;

-- GetChatClientPendingCall returns the pending row of an assistant message
-- of the chat, and no row once the message is deleted.
-- name: GetChatClientPendingCall :one
SELECT p.*
FROM chat_client_pending_calls p
JOIN chat_messages m ON m.id = p.assistant_message_id AND m.chat_id = p.chat_id
WHERE p.chat_id = @chat_id::uuid
    AND p.assistant_message_id = @assistant_message_id::bigint
    AND NOT m.deleted;

-- DeleteChatClientPendingCall removes a pending row. It also removes the row
-- of a deleted message, so cleanup works after an edit.
-- name: DeleteChatClientPendingCall :execrows
DELETE FROM chat_client_pending_calls
WHERE chat_id = @chat_id::uuid
    AND assistant_message_id = @assistant_message_id::bigint
    AND provider_call_id = @provider_call_id::text;

-- DeleteChatClientPendingCalls removes every pending row of a chat, those of
-- deleted messages too. It reads no args, so a row dbcrypt cannot decrypt
-- does not block it.
-- name: DeleteChatClientPendingCalls :execrows
DELETE FROM chat_client_pending_calls
WHERE chat_id = @chat_id::uuid;
