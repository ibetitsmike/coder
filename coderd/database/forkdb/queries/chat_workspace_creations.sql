-- name: GetChatWorkspaceCreationLimitHit :one
-- Is GetChatCreationLimitHit for the workspaces that chats create.
WITH created AS (
	SELECT w.root_chat_id, w.created_at
	FROM chat_workspace_creations w
	WHERE w.owner_id = @owner_id::uuid
		AND w.organization_id = @organization_id::uuid
		AND w.created_at > NOW() - INTERVAL '1 hour'
), hits AS (
	SELECT 'root_chat'::text AS scope, c.created_at, @per_root_chat::int AS max_count,
		ROW_NUMBER() OVER (ORDER BY c.created_at DESC) AS newest
	FROM created c
	WHERE c.root_chat_id = @root_chat_id::uuid
	UNION ALL
	SELECT 'user'::text, c.created_at, @per_user::int,
		ROW_NUMBER() OVER (ORDER BY c.created_at DESC)
	FROM created c
)
SELECT hits.scope, hits.created_at
FROM hits
WHERE hits.newest = hits.max_count
ORDER BY hits.created_at DESC, hits.scope
LIMIT 1;

-- name: InsertChatWorkspaceCreation :exec
-- Records a workspace that a chat creates, and deletes the owner's records
-- that are older than a day.
WITH expired AS (
	DELETE FROM chat_workspace_creations w
	WHERE w.owner_id = @owner_id
		AND w.organization_id = @organization_id
		AND w.created_at < NOW() - INTERVAL '1 day'
)
INSERT INTO chat_workspace_creations (workspace_id, organization_id, owner_id, root_chat_id)
VALUES (@workspace_id, @organization_id, @owner_id, @root_chat_id);
