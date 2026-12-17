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
INSERT INTO chat_staged_files (id, chat_id, owner_id, organization_id, name, media_type, size_bytes, upload_id, expires_at)
SELECT @id::uuid, c.id, c.owner_id, c.organization_id, @name::text, @media_type::text, @size_bytes::bigint, sqlc.narg('upload_id')::uuid,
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
        AND NOT (state = 'delivering' AND COALESCE(lease_expires_at > clock_timestamp(), false))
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

-- name: DeleteChatStagedFilesRemovedFromQueuedMessage :execrows
-- Deletes the files that a queue edit removed from a queued message, with
-- their bytes. The files in keep_ids keep their pin. A NULL keep_ids keeps
-- none. A removed file does not return to the chat's staged files, so it
-- cannot attach to a later message.
DELETE FROM chat_staged_files
WHERE chat_id = @chat_id::uuid
    AND queued_message_id = @queued_message_id::bigint
    AND state = 'queued'
    AND NOT (id = ANY(COALESCE(@keep_ids::uuid[], '{}'::uuid[])));

-- name: CancelChatStagedFileUploadsRemovedFromQueuedMessage :execrows
-- Cancels the upload IDs of the files that
-- DeleteChatStagedFilesRemovedFromQueuedMessage deletes, so a late retry
-- of such an upload stores nothing. Run it first, in the same transaction:
-- it locks the upload IDs before the files, as a reserve or cancel of an
-- upload does.
INSERT INTO chat_staged_file_uploads (chat_id, upload_id, canceled)
SELECT f.chat_id, f.upload_id, true
FROM chat_staged_files f
WHERE f.chat_id = @chat_id::uuid
    AND f.queued_message_id = @queued_message_id::bigint
    AND f.state = 'queued'
    AND f.upload_id IS NOT NULL
    AND NOT (f.id = ANY(COALESCE(@keep_ids::uuid[], '{}'::uuid[])))
ORDER BY f.upload_id
ON CONFLICT (chat_id, upload_id) DO UPDATE SET canceled = true;

-- name: CancelChatStagedFileUploadsRemovedFromMessage :execrows
-- Cancels the upload IDs of the files that an edit of a message in the
-- history removed, so a late retry of such an upload stores nothing. Run it
-- before DeleteChatStagedFilesRemovedFromMessage, in the same transaction:
-- it locks the upload IDs before the files, as a reserve or cancel of an
-- upload does.
INSERT INTO chat_staged_file_uploads (chat_id, upload_id, canceled)
SELECT f.chat_id, f.upload_id, true
FROM chat_staged_files f
WHERE f.chat_id = @chat_id::uuid
    AND f.message_id = @message_id::bigint
    AND f.upload_id IS NOT NULL
    AND NOT (f.id = ANY(COALESCE(@keep_ids::uuid[], '{}'::uuid[])))
ORDER BY f.upload_id
ON CONFLICT (chat_id, upload_id) DO UPDATE SET canceled = true;

-- name: DeleteChatStagedFilesRemovedFromMessage :execrows
-- Deletes the files that an edit of a message in the history removed, with
-- their bytes. The files in keep_ids stay. A NULL keep_ids keeps none. A
-- file that a delivery holds stays until the delivery ends, and then fails
-- because its message was edited away.
DELETE FROM chat_staged_files
WHERE chat_id = @chat_id::uuid
    AND message_id = @message_id::bigint
    AND state <> 'delivering'
    AND NOT (id = ANY(COALESCE(@keep_ids::uuid[], '{}'::uuid[])));

-- name: MoveChatStagedFilesToMessage :many
-- Moves the files in ids that an edited message held to the message that
-- replaced it. They keep their state, pin and delivered location. Run it
-- under the chat row lock.
UPDATE chat_staged_files f
SET message_id = @to_message_id::bigint, updated_at = now()
WHERE f.chat_id = @chat_id::uuid
    AND f.message_id = @from_message_id::bigint
    AND f.id = ANY(@ids::uuid[])
    AND EXISTS (SELECT 1 FROM chat_messages m WHERE m.id = @to_message_id::bigint AND m.chat_id = f.chat_id)
RETURNING f.*;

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

-- name: FailMismatchedChatStagedFiles :many
-- Fails the files that wait for a workspace that the chat is no longer
-- bound to. They are never delivered to the new workspace.
UPDATE chat_staged_files f
SET state = 'failed',
    error = 'The chat changed workspaces before the file was delivered.',
    attempt_id = NULL,
    lease_expires_at = NULL,
    updated_at = now()
WHERE f.chat_id = @chat_id::uuid
    AND (f.state = 'pending' OR (f.state = 'delivering' AND f.lease_expires_at <= clock_timestamp()))
    AND f.target_workspace_id IS NOT NULL
    AND EXISTS (SELECT 1 FROM chats c WHERE c.id = f.chat_id AND c.workspace_id IS NOT NULL AND c.workspace_id <> f.target_workspace_id)
RETURNING f.id;

-- name: ListChatsWithDeliverableStagedFiles :many
-- Lists a page of the bound, unarchived chats after after_id that have a
-- pinned file to deliver: a pending file, or a delivery whose lease ended.
-- It includes files pinned to another workspace, which the worker fails.
SELECT DISTINCT f.chat_id
FROM chat_staged_files f
JOIN chats c ON c.id = f.chat_id
WHERE f.chat_id > @after_id::uuid
    AND c.workspace_id IS NOT NULL
    AND NOT c.archived
    AND f.target_workspace_id IS NOT NULL
    AND f.expires_at > now()
    AND (f.state = 'pending' OR (f.state = 'delivering' AND f.lease_expires_at <= clock_timestamp()))
ORDER BY f.chat_id
LIMIT @limit_count::int;

-- name: ClaimChatStagedFile :one
-- Leases the oldest file of the chat that may be delivered to the current
-- binding: a pending file, or a delivery whose lease expired. attempts
-- counts the claims, so a claim after the first one knows that an earlier
-- attempt may have written the file.
--
-- Only the oldest file of the chat that waits or is being delivered can be
-- claimed, so one attempt at a time delivers the files of a chat, in order,
-- across replicas. A live lease on that file returns no row. The inner
-- select waits for the row lock instead of skipping it: a claim that waits
-- for another claim reads the row it committed and returns no row.
UPDATE chat_staged_files
SET state = 'delivering',
    attempt_id = @attempt_id::uuid,
    lease_expires_at = clock_timestamp() + make_interval(secs => @lease_seconds::integer),
    attempts = attempts + 1,
    error = '',
    updated_at = now()
WHERE id = (
    SELECT f.id
    FROM chat_staged_files f
    JOIN chats c ON c.id = f.chat_id
    WHERE f.chat_id = @chat_id::uuid
        AND f.target_workspace_id = c.workspace_id
        AND f.expires_at > now()
        AND f.state IN ('pending', 'delivering')
    ORDER BY f.created_at, f.id
    LIMIT 1
    FOR UPDATE OF f
)
    AND (state = 'pending' OR lease_expires_at <= clock_timestamp())
RETURNING *;

-- name: RenewChatStagedFileLease :execrows
-- Extends a live lease. Leases use clock_timestamp(), not the transaction
-- start, so a lease is live while lease_expires_at > clock_timestamp() and
-- claimable once it is not. An attempt whose lease ended cannot renew, even
-- before another claim takes the file or inside a transaction that started
-- earlier.
UPDATE chat_staged_files
SET lease_expires_at = clock_timestamp() + make_interval(secs => @lease_seconds::integer), updated_at = now()
WHERE id = @id::uuid AND chat_id = @chat_id::uuid AND state = 'delivering' AND attempt_id = @attempt_id::uuid
    AND lease_expires_at > clock_timestamp();

-- name: PublishChatStagedFileDelivery :one
-- Records where an attempt delivered the file. It returns no row when the
-- lease of the attempt ended by the database clock, another attempt holds
-- the file, the file is pinned to another workspace, or the chat is no
-- longer bound to the workspace. The row keeps attempt_id, so an attempt
-- that lost the reply can read the row to learn that it published.
UPDATE chat_staged_files f
SET state = 'delivered',
    delivered_workspace_id = @workspace_id::uuid,
    delivered_agent_id = @agent_id::uuid,
    delivered_path = @path::text,
    lease_expires_at = NULL,
    error = '',
    updated_at = now()
WHERE f.id = @id::uuid
    AND f.chat_id = @chat_id::uuid
    AND f.state = 'delivering'
    AND f.attempt_id = @attempt_id::uuid
    AND f.lease_expires_at > clock_timestamp()
    AND f.target_workspace_id = @workspace_id::uuid
    AND EXISTS (SELECT 1 FROM chats c WHERE c.id = f.chat_id AND c.workspace_id = @workspace_id::uuid)
RETURNING f.*;

-- name: DeleteChatStagedFileChunks :execrows
-- Drops the bytes of a delivered file.
DELETE FROM chat_staged_file_chunks c
USING chat_staged_files f
WHERE c.staged_file_id = f.id AND f.id = @id::uuid AND f.chat_id = @chat_id::uuid AND f.state = 'delivered';

-- name: FailChatStagedFileAttempt :execrows
-- Ends an attempt that did not deliver the file. A final failure waits for
-- a retry. Any other failure returns the file to pending. An attempt whose
-- lease ended changes nothing. The file is claimable again as it is.
UPDATE chat_staged_files
SET state = CASE WHEN @final::boolean THEN 'failed' ELSE 'pending' END,
    error = @error::text,
    attempt_id = NULL,
    lease_expires_at = NULL,
    updated_at = now()
WHERE id = @id::uuid AND chat_id = @chat_id::uuid AND state = 'delivering' AND attempt_id = @attempt_id::uuid
    AND lease_expires_at > clock_timestamp();

-- name: RetryChatStagedFile :one
-- Returns a failed file to pending. It keeps its pin, so it returns no row
-- while the chat is bound to another workspace.
UPDATE chat_staged_files f
SET state = 'pending', error = '', updated_at = now()
WHERE f.id = @id::uuid
    AND f.chat_id = @chat_id::uuid
    AND f.state = 'failed'
    AND f.expires_at > now()
    AND EXISTS (
        SELECT 1 FROM chats c
        WHERE c.id = f.chat_id
            AND (f.target_workspace_id IS NULL OR c.workspace_id IS NULL OR c.workspace_id = f.target_workspace_id)
    )
RETURNING *;

-- name: LockChatStagedFileUpload :one
-- Records the client upload ID of the chat and locks it until the
-- transaction ends, so the requests of one upload run one at a time. It
-- returns whether the upload was canceled.
INSERT INTO chat_staged_file_uploads (chat_id, upload_id)
VALUES (@chat_id::uuid, @upload_id::uuid)
ON CONFLICT (chat_id, upload_id) DO UPDATE SET canceled = chat_staged_file_uploads.canceled
RETURNING canceled;

-- name: GetChatStagedFileByUploadID :one
-- Locks the file that an upload ID stored, so its state holds until the
-- transaction ends.
SELECT * FROM chat_staged_files WHERE chat_id = @chat_id::uuid AND upload_id = @upload_id::uuid FOR UPDATE;

-- name: CancelChatStagedFileUpload :execrows
-- Marks a locked upload ID canceled. A later request with it stores nothing.
UPDATE chat_staged_file_uploads
SET canceled = true
WHERE chat_id = @chat_id::uuid AND upload_id = @upload_id::uuid;

-- name: DeleteOldChatStagedFileUploads :execrows
-- Deletes a batch of upload IDs older than any staged file can live.
DELETE FROM chat_staged_file_uploads
WHERE (chat_id, upload_id) IN (
    SELECT chat_id, upload_id
    FROM chat_staged_file_uploads
    WHERE created_at < now() - interval '8 days'
    ORDER BY created_at
    LIMIT @limit_count::int
);
