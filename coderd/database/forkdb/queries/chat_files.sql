-- name: InsertChatFileIfAbsent :execrows
-- Inserts a chat file with a caller-chosen ID. A second insert with the same
-- ID does nothing, so a nested tool call that runs again stores one file.
INSERT INTO chat_files (id, owner_id, organization_id, name, mimetype, data)
VALUES (@id::uuid, @owner_id::uuid, @organization_id::uuid, @name::text, @mimetype::text, @data::bytea)
ON CONFLICT (id) DO NOTHING;
