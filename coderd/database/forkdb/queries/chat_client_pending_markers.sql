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

-- ClaimChatClientPendingMarkerPost writes the post claim of a marker once.
-- The caller passes a new server generated id. It claims only a marker with
-- no claim, of a live assistant message of the chat, that names the provider
-- call and original input digest, while a pending row of that message names
-- the same call and digest. It reads no args, so it needs no dbcrypt key,
-- and it stores no result or args. It never overwrites or clears a claim: a
-- second claim, a mismatch, a deleted message or a missing pending row
-- returns no row, which means no winner. Concurrent claims wait on the
-- marker's row lock, so exactly one wins, and a claim that rolls back
-- leaves the marker unclaimed. It locks the pending row FOR SHARE, so a
-- delete of the row that commits first makes it claim nothing, and a later
-- delete waits for it. It takes the pending row before the marker, in the
-- order the chatstate deletes take them. The nil UUID fails the column
-- check.
-- name: ClaimChatClientPendingMarkerPost :one
UPDATE chat_client_pending_markers k
SET post_claim_id = @post_claim_id::uuid
WHERE k.chat_id = @chat_id::uuid
    AND k.assistant_message_id = @assistant_message_id::bigint
    AND k.provider_call_id = @provider_call_id::text
    AND k.original_input_digest = @original_input_digest::bytea
    AND k.post_claim_id IS NULL
    AND EXISTS (
        SELECT 1
        FROM chat_client_pending_calls p
        WHERE p.chat_id = k.chat_id
            AND p.assistant_message_id = k.assistant_message_id
            AND p.provider_call_id = k.provider_call_id
            AND p.original_input_digest = k.original_input_digest
        FOR SHARE
    )
    AND EXISTS (
        SELECT 1
        FROM chat_messages m
        WHERE m.id = k.assistant_message_id
            AND m.chat_id = k.chat_id
            AND m.role = 'assistant'
            AND NOT m.deleted
    )
RETURNING *;

-- DeleteChatClientPendingMarker removes a marker, claimed or not. It also
-- removes the marker of a deleted message, so cleanup works after an edit.
-- name: DeleteChatClientPendingMarker :execrows
DELETE FROM chat_client_pending_markers
WHERE chat_id = @chat_id::uuid
    AND assistant_message_id = @assistant_message_id::bigint
    AND provider_call_id = @provider_call_id::text;

-- DeleteChatClientPendingMarkers removes every marker of a chat, claimed or
-- not, those of deleted messages too.
-- name: DeleteChatClientPendingMarkers :execrows
DELETE FROM chat_client_pending_markers
WHERE chat_id = @chat_id::uuid;
