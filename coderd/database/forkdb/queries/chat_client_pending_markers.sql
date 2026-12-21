-- InsertChatClientPendingMarker records the marker of a pending client
-- control action. It inserts only when a pending row of a live assistant
-- message of the chat names the same provider call and original input
-- digest. It reads no args, so it needs no dbcrypt key. It never overwrites:
-- it returns no row when the message holds a marker already or no pending
-- row matches, and the caller reads the marker back to tell a retry from a
-- conflict.
-- name: InsertChatClientPendingMarker :one
INSERT INTO chat_client_pending_markers (
    chat_id, assistant_message_id, provider_call_id, original_input_digest,
    created_at
)
SELECT
    p.chat_id, p.assistant_message_id, p.provider_call_id,
    p.original_input_digest, @now::timestamptz
FROM chat_client_pending_calls p
JOIN chat_messages m ON m.id = p.assistant_message_id AND m.chat_id = p.chat_id
WHERE p.chat_id = @chat_id::uuid
    AND p.assistant_message_id = @assistant_message_id::bigint
    AND p.provider_call_id = @provider_call_id::text
    AND p.original_input_digest = @original_input_digest::bytea
    AND m.role = 'assistant'
    AND NOT m.deleted
ON CONFLICT DO NOTHING
RETURNING *;

-- GetChatClientPendingMarker returns the marker of an assistant message of
-- the chat, and no row once the message is deleted. It does not need the
-- pending row, so it still returns the marker after the payload is gone.
-- name: GetChatClientPendingMarker :one
SELECT k.*
FROM chat_client_pending_markers k
JOIN chat_messages m ON m.id = k.assistant_message_id AND m.chat_id = k.chat_id
WHERE k.chat_id = @chat_id::uuid
    AND k.assistant_message_id = @assistant_message_id::bigint
    AND NOT m.deleted;

-- DeleteChatClientPendingMarker removes a marker. It also removes the marker
-- of a deleted message, so cleanup works after an edit.
-- name: DeleteChatClientPendingMarker :execrows
DELETE FROM chat_client_pending_markers
WHERE chat_id = @chat_id::uuid
    AND assistant_message_id = @assistant_message_id::bigint
    AND provider_call_id = @provider_call_id::text;

-- DeleteChatClientPendingMarkers removes every marker of a chat, those of
-- deleted messages too.
-- name: DeleteChatClientPendingMarkers :execrows
DELETE FROM chat_client_pending_markers
WHERE chat_id = @chat_id::uuid;
