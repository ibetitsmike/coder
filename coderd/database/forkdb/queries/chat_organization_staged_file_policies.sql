-- name: GetChatOrganizationStagedFilePolicy :one
SELECT * FROM chat_organization_staged_file_policies WHERE organization_id = @organization_id::uuid;

-- name: UpsertChatOrganizationStagedFilePolicy :one
INSERT INTO chat_organization_staged_file_policies (organization_id, max_file_bytes, max_chat_bytes, max_chat_files, max_organization_bytes, retention_seconds, allowed_media_types, blocked_media_types)
VALUES (@organization_id, sqlc.narg('max_file_bytes')::bigint, sqlc.narg('max_chat_bytes')::bigint, sqlc.narg('max_chat_files')::integer, sqlc.narg('max_organization_bytes')::bigint, sqlc.narg('retention_seconds')::integer, @allowed_media_types::text[], @blocked_media_types::text[])
ON CONFLICT (organization_id) DO UPDATE SET
    max_file_bytes = EXCLUDED.max_file_bytes,
    max_chat_bytes = EXCLUDED.max_chat_bytes,
    max_chat_files = EXCLUDED.max_chat_files,
    max_organization_bytes = EXCLUDED.max_organization_bytes,
    retention_seconds = EXCLUDED.retention_seconds,
    allowed_media_types = EXCLUDED.allowed_media_types,
    blocked_media_types = EXCLUDED.blocked_media_types,
    updated_at = now()
RETURNING *;
