-- GetChatsByMCPServerConfigID lists the unarchived chats that selected an MCP
-- server config. Deleting the config removes its ID from these chats, so the
-- caller reads them first, in the same transaction, to tell them afterwards.
-- name: GetChatsByMCPServerConfigID :many
SELECT id, last_model_config_id
FROM chats
WHERE @mcp_server_config_id::uuid = ANY(mcp_server_ids)
    AND archived = false
ORDER BY id;
