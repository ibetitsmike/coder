-- InsertChatToolCallFile records the file an attach_file or propose_plan call
-- stored. It returns 0 when the call is recorded already, and the caller then
-- rolls back the file it stored. It runs under the chat row lock, so a
-- concurrent run of the same call sees the committed record of the first.
-- plan_path is NULL except for a propose_plan call that gave no path.
-- name: InsertChatToolCallFile :execrows
INSERT INTO chat_tool_call_files (chat_id, tool_call_id, file_id, plan_path)
VALUES (@chat_id::uuid, @tool_call_id::uuid, @file_id::uuid, sqlc.narg('plan_path')::text)
ON CONFLICT (chat_id, tool_call_id) DO NOTHING;

-- GetChatToolCallFile returns the record of a call with the metadata of its
-- file. file_exists is false when the attachment cap or a delete removed the
-- file, and linked is false when the file is no longer linked to the chat.
-- name: GetChatToolCallFile :one
SELECT
    r.file_id,
    r.plan_path,
    (f.id IS NOT NULL)::boolean AS file_exists,
    EXISTS (
        SELECT 1 FROM chat_file_links l
        WHERE l.chat_id = r.chat_id AND l.file_id = r.file_id
    )::boolean AS linked,
    COALESCE(f.owner_id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS owner_id,
    COALESCE(f.name, '')::text AS name,
    COALESCE(f.mimetype, '')::text AS mimetype,
    COALESCE(octet_length(f.data), 0)::bigint AS size
FROM chat_tool_call_files r
LEFT JOIN chat_files f ON f.id = r.file_id
WHERE r.chat_id = @chat_id::uuid AND r.tool_call_id = @tool_call_id::uuid;
