-- name: AcquireChatStagedFileQuotaLock :exec
-- Serializes the staged file reservations of the organization of a chat
-- until the transaction ends. Run it as its own statement before
-- GetChatStagedFileUsage, so that the usage read takes a snapshot that sees
-- every reservation committed before the lock was granted.
SELECT pg_advisory_xact_lock(hashtextextended('chat_staged_files:' || organization_id::text, 0))
FROM chats
WHERE id = @chat_id::uuid;

-- name: GetChatStagedFileUsage :one
-- Returns the bytes and files that the chat holds and the bytes that its
-- organization holds. Every state but delivered holds its reserved size.
SELECT
    c.organization_id,
    COALESCE((SELECT sum(f.size_bytes) FROM chat_staged_files f WHERE f.chat_id = c.id AND f.state <> 'delivered'), 0)::bigint AS chat_bytes,
    (SELECT count(*) FROM chat_staged_files f WHERE f.chat_id = c.id AND f.state <> 'delivered')::bigint AS chat_files,
    COALESCE((SELECT sum(f.size_bytes) FROM chat_staged_files f WHERE f.organization_id = c.organization_id AND f.state <> 'delivered'), 0)::bigint AS organization_bytes
FROM chats c
WHERE c.id = @chat_id::uuid;

-- name: InsertChatStagedFile :one
-- Reserves size_bytes for an upload. The owner and organization come from
-- the chat, so a caller cannot charge another organization.
INSERT INTO chat_staged_files (id, chat_id, owner_id, organization_id, name, media_type, size_bytes, expires_at)
SELECT @id::uuid, c.id, c.owner_id, c.organization_id, @name::text, @media_type::text, @size_bytes::bigint,
    now() + make_interval(secs => @retention_seconds::integer)
FROM chats c
WHERE c.id = @chat_id::uuid
RETURNING *;

-- name: InsertChatStagedFileChunk :execrows
-- Appends the next chunk of an upload. It writes nothing and returns 0 when
-- the file is not uploading or the chunk would pass the reserved size.
WITH f AS (
    UPDATE chat_staged_files
    SET received_bytes = received_bytes + octet_length(@data::bytea), updated_at = now()
    WHERE id = @staged_file_id::uuid
        AND chat_id = @chat_id::uuid
        AND state = 'uploading'
        AND received_bytes + octet_length(@data::bytea) <= size_bytes
    RETURNING id
)
INSERT INTO chat_staged_file_chunks (staged_file_id, seq, data)
SELECT f.id, COALESCE((SELECT max(c.seq) + 1 FROM chat_staged_file_chunks c WHERE c.staged_file_id = f.id), 0), @data::bytea
FROM f;

-- name: FinishChatStagedFileUpload :one
-- Marks a fully received upload as staged. It returns no row when the
-- upload is not complete.
UPDATE chat_staged_files
SET state = 'staged', sha256 = @sha256::bytea, updated_at = now()
WHERE id = @id::uuid
    AND chat_id = @chat_id::uuid
    AND state = 'uploading'
    AND received_bytes = size_bytes
RETURNING *;

-- name: GetChatStagedFile :one
SELECT * FROM chat_staged_files WHERE id = @id::uuid AND chat_id = @chat_id::uuid;

-- name: ListChatStagedFiles :many
SELECT * FROM chat_staged_files WHERE chat_id = @chat_id::uuid ORDER BY created_at, id;

-- name: GetChatStagedFileChunk :one
SELECT c.data
FROM chat_staged_file_chunks c
JOIN chat_staged_files f ON f.id = c.staged_file_id
WHERE f.id = @staged_file_id::uuid AND f.chat_id = @chat_id::uuid AND c.seq = @seq::integer;

-- name: DeleteChatStagedFile :execrows
-- Cancels a staged file and releases its bytes. A file that a delivery
-- holds stays until the delivery ends.
DELETE FROM chat_staged_files
WHERE id = @id::uuid AND chat_id = @chat_id::uuid AND state <> 'delivering';

-- name: DeleteExpiredChatStagedFiles :execrows
-- Deletes a batch of staged files past their retention, and of uploads that
-- received no chunk for idle_seconds. A delivery that holds a live lease
-- stays. The chunks go with their file. It runs on the database clock that
-- stamps expires_at and updated_at.
--
-- The batch locks its rows and skips the rows that another transaction
-- holds, such as a chunk append or a lease renewal in progress. A row that
-- such a transaction changed before the lock is granted is checked again on
-- its new version, so a refreshed upload or lease stays.
WITH old AS (
    SELECT id
    FROM chat_staged_files
    WHERE (expires_at < now() OR (state = 'uploading' AND updated_at < now() - make_interval(secs => @idle_seconds::integer)))
        AND NOT (state = 'delivering' AND COALESCE(lease_expires_at > now(), false))
    ORDER BY expires_at
    LIMIT @limit_count::int
    FOR UPDATE SKIP LOCKED
)
DELETE FROM chat_staged_files
WHERE id IN (SELECT id FROM old);

-- name: QueueChatStagedFiles :many
-- Moves staged files of the chat to a queued owner message and pins them to
-- the binding of the chat. Run it under the chat row lock. A file that the
-- same queued message already holds is returned unchanged, so a replay or a
-- queue edit keeps its pin. The caller checks that every ID came back.
UPDATE chat_staged_files f
SET state = 'queued',
    queued_message_id = @queued_message_id::bigint,
    target_workspace_id = CASE WHEN f.state = 'staged' THEN (SELECT c.workspace_id FROM chats c WHERE c.id = f.chat_id) ELSE f.target_workspace_id END,
    updated_at = now()
WHERE f.chat_id = @chat_id::uuid
    AND f.id = ANY(@ids::uuid[])
    AND f.expires_at > now()
    AND (f.state = 'staged' OR (f.state = 'queued' AND f.queued_message_id = @queued_message_id::bigint))
    AND EXISTS (SELECT 1 FROM chat_queued_messages q WHERE q.id = @queued_message_id::bigint AND q.chat_id = f.chat_id)
RETURNING f.id;

-- name: ReleaseChatStagedFilesFromQueuedMessage :execrows
-- Gives the files that a queued message holds back to the chat, except the
-- files in keep_ids, which keep their pin. A NULL keep_ids keeps none.
UPDATE chat_staged_files
SET state = 'staged', queued_message_id = NULL, target_workspace_id = NULL, updated_at = now()
WHERE chat_id = @chat_id::uuid
    AND queued_message_id = @queued_message_id::bigint
    AND state = 'queued'
    AND NOT (id = ANY(COALESCE(@keep_ids::uuid[], '{}'::uuid[])));

-- name: SubmitChatStagedFiles :many
-- Submits staged files of the chat with an owner message in the history and
-- pins them to the binding of the chat. Run it under the chat row lock. A
-- file that the same message already submitted is returned unchanged. The
-- caller checks that every ID came back.
UPDATE chat_staged_files f
SET state = CASE WHEN f.state = 'staged' THEN 'pending' ELSE f.state END,
    message_id = @message_id::bigint,
    target_workspace_id = CASE WHEN f.state = 'staged' THEN (SELECT c.workspace_id FROM chats c WHERE c.id = f.chat_id) ELSE f.target_workspace_id END,
    updated_at = now()
WHERE f.chat_id = @chat_id::uuid
    AND f.id = ANY(@ids::uuid[])
    AND f.expires_at > now()
    AND (f.state = 'staged' OR (f.state IN ('pending', 'delivering', 'delivered', 'failed') AND f.message_id = @message_id::bigint))
    AND EXISTS (SELECT 1 FROM chat_messages m WHERE m.id = @message_id::bigint AND m.chat_id = f.chat_id)
RETURNING f.id;

-- name: PromoteQueuedChatStagedFiles :many
-- Moves the files that a queued message holds to the message that it
-- became in the history. They keep their pin. A file past its retention
-- stays queued, and the queued message gives it back when it is deleted.
UPDATE chat_staged_files f
SET state = 'pending', message_id = @message_id::bigint, queued_message_id = NULL, updated_at = now()
WHERE f.chat_id = @chat_id::uuid
    AND f.queued_message_id = @queued_message_id::bigint
    AND f.state = 'queued'
    AND f.expires_at > now()
    AND EXISTS (SELECT 1 FROM chat_messages m WHERE m.id = @message_id::bigint AND m.chat_id = f.chat_id)
RETURNING f.id;
