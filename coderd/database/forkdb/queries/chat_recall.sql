-- name: GetChatRecallSettings :one
SELECT * FROM chat_recall_settings WHERE organization_id = @organization_id::uuid;

-- name: UpsertChatRecallSettings :one
INSERT INTO chat_recall_settings (organization_id, ai_provider_id, embedding_model)
VALUES (@organization_id, @ai_provider_id, @embedding_model::text)
ON CONFLICT (organization_id) DO UPDATE SET
    ai_provider_id = EXCLUDED.ai_provider_id,
    embedding_model = EXCLUDED.embedding_model,
    updated_at = now()
RETURNING *;

-- Turns recall off for an organization. A pass that is running loses its
-- cursor and stores nothing more. Delete the excerpts in a later statement of
-- the same transaction, so it sees what the pass stored before that.
-- name: DeleteChatRecallSettings :exec
WITH settings AS (
    DELETE FROM chat_recall_settings WHERE organization_id = @organization_id::uuid
)
DELETE FROM chat_recall_cursors
USING chats
WHERE chats.id = chat_recall_cursors.chat_id
    AND chats.organization_id = @organization_id::uuid;

-- name: DeleteChatRecallChunksByOrganizationID :exec
DELETE FROM chat_recall_chunks
USING chats
WHERE chats.id = chat_recall_chunks.chat_id
    AND chats.organization_id = @organization_id::uuid;

-- Adds a cursor for each top-level chat that lacks one in the organizations
-- with a recall setting. Subagent chats are not indexed.
-- name: EnsureChatRecallCursors :execrows
INSERT INTO chat_recall_cursors (chat_id, next_run_at)
SELECT c.id, @now::timestamptz
FROM chats c
JOIN chat_recall_settings s ON s.organization_id = c.organization_id
WHERE c.parent_chat_id IS NULL
    AND NOT EXISTS (SELECT 1 FROM chat_recall_cursors r WHERE r.chat_id = c.id)
ON CONFLICT (chat_id) DO NOTHING;

-- Claims the most recently used chat whose history or embedding model changed
-- since its last full pass. The claim moves next_run_at to @lease_until, so
-- other replicas skip the chat until the pass ends or its lease runs out.
-- name: ClaimDueChatRecallCursor :one
WITH due AS (
    SELECT r.chat_id, c.owner_id, c.organization_id, c.history_version, s.ai_provider_id, s.embedding_model
    FROM chat_recall_cursors r
    JOIN chats c ON c.id = r.chat_id
    JOIN chat_recall_settings s ON s.organization_id = c.organization_id
    WHERE r.next_run_at <= @now::timestamptz
        AND (r.history_version <> c.history_version OR r.embedding_model <> s.embedding_model)
    ORDER BY c.updated_at DESC, c.id
    LIMIT 1
    FOR UPDATE OF r SKIP LOCKED
)
UPDATE chat_recall_cursors r
SET next_run_at = @lease_until::timestamptz
FROM due
WHERE r.chat_id = due.chat_id
RETURNING r.chat_id, r.attempts, due.owner_id, due.organization_id, due.history_version, due.ai_provider_id, due.embedding_model;

-- Moves the lease of a running pass. It changes no row when the pass lost its
-- lease or its cursor, or when its organization no longer uses the model.
-- name: RenewChatRecallLease :execrows
UPDATE chat_recall_cursors r
SET next_run_at = @lease_until::timestamptz
WHERE r.chat_id = @chat_id::uuid
    AND r.next_run_at = @lease::timestamptz
    AND EXISTS (
        SELECT 1
        FROM chats c
        JOIN chat_recall_settings s ON s.organization_id = c.organization_id
        WHERE c.id = r.chat_id AND s.embedding_model = @embedding_model::text
    );

-- Ends a full pass.
-- name: FinishChatRecallPass :execrows
UPDATE chat_recall_cursors
SET
    history_version = @history_version::bigint,
    embedding_model = @embedding_model::text,
    next_run_at = @next_run_at::timestamptz,
    attempts = 0
WHERE chat_id = @chat_id::uuid AND next_run_at = @lease::timestamptz;

-- Ends a failed pass. What it stored stays, and the next pass goes on from
-- there.
-- name: FailChatRecallPass :execrows
UPDATE chat_recall_cursors
SET
    next_run_at = @next_run_at::timestamptz,
    attempts = attempts + 1
WHERE chat_id = @chat_id::uuid AND next_run_at = @lease::timestamptz;

-- Deletes the excerpts of a chat that another model embedded or that hold
-- text of a deleted message.
-- name: DeleteStaleChatRecallChunks :execrows
DELETE FROM chat_recall_chunks k
WHERE k.chat_id = @chat_id::uuid
    AND (
        k.embedding_model <> @embedding_model::text
        OR EXISTS (
            SELECT 1
            FROM chat_messages m
            WHERE m.id = ANY (k.message_ids) AND m.deleted
        )
    );

-- name: GetLastChatRecallChunk :one
SELECT * FROM chat_recall_chunks WHERE chat_id = @chat_id::uuid ORDER BY id DESC LIMIT 1;

-- name: DeleteChatRecallChunk :exec
DELETE FROM chat_recall_chunks WHERE chat_id = @chat_id::uuid AND id = @id::bigint;

-- name: InsertChatRecallChunk :exec
INSERT INTO chat_recall_chunks (
    chat_id,
    message_ids,
    first_piece,
    session_started_at,
    started_at,
    ended_at,
    content,
    embedding,
    embedding_model
) VALUES (
    @chat_id,
    @message_ids::bigint[],
    @first_piece,
    @session_started_at,
    @started_at,
    @ended_at,
    @content,
    @embedding,
    @embedding_model
);

-- name: GetChatRecallChunksByChatID :many
SELECT * FROM chat_recall_chunks WHERE chat_id = @chat_id::uuid ORDER BY id;

-- Lists the prompts of every wake-up of a chat. A message that starts with one
-- was sent by the server, not typed by the user.
-- name: GetChatWakeupPromptsByChatID :many
SELECT DISTINCT prompt FROM chat_wakeups WHERE chat_id = @chat_id::uuid AND prompt <> '';

-- Lists the excerpts of a user's chats in an organization, chat by chat, a
-- page at a time.
-- name: ListChatRecallChunks :many
SELECT k.*
FROM chat_recall_chunks k
JOIN chats c ON c.id = k.chat_id
WHERE c.owner_id = @owner_id::uuid
    AND c.organization_id = @organization_id::uuid
    AND (k.chat_id, k.id) > (@after_chat_id::uuid, @after_id::bigint)
ORDER BY k.chat_id, k.id
LIMIT @limit_val::int;

-- Leaves out excerpts with text of a deleted message, which the indexer has
-- not replaced yet.
-- name: GetChatRecallChunksByIDs :many
SELECT k.*
FROM chat_recall_chunks k
JOIN chats c ON c.id = k.chat_id
WHERE k.id = ANY (@ids::bigint[])
    AND c.owner_id = @owner_id::uuid
    AND c.organization_id = @organization_id::uuid
    AND NOT EXISTS (
        SELECT 1
        FROM chat_messages m
        WHERE m.id = ANY (k.message_ids) AND m.deleted
    );
