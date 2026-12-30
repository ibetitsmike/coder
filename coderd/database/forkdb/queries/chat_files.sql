-- name: InsertChatFileIfAbsent :execrows
-- Inserts a chat file with a caller-chosen ID. A second insert with the same
-- ID does nothing, so a nested tool call that runs again stores one file.
INSERT INTO chat_files (id, owner_id, organization_id, name, mimetype, data)
VALUES (@id::uuid, @owner_id::uuid, @organization_id::uuid, @name::text, @mimetype::text, @data::bytea)
ON CONFLICT (id) DO NOTHING;

-- name: GetChatFileInfo :one
-- Returns what describes a chat file. octet_length reads the stored length,
-- not the content.
SELECT id, owner_id, organization_id, created_at, name, mimetype, octet_length(data)::bigint AS size_bytes
FROM chat_files
WHERE id = @id::uuid;

-- name: GetChatFilePiece :one
-- Returns length bytes of a chat file from start_at, which counts from 1.
SELECT substr(data, @start_at::int, @length::int)::bytea AS piece
FROM chat_files
WHERE id = @id::uuid;
