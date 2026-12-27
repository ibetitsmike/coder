-- name: GetChatCreationLimitHit :one
-- Returns the creation limit that the new chat @chat_id would exceed, and no
-- row when it is within both. A limit of N is hit when N chats were created in
-- the last hour. created_at belongs to the Nth newest, so one more is possible
-- an hour after it. If both limits are hit, the row blocks longer. Subagents
-- and the chats of automations count, archived ones too, but not a subagent
-- that was archived before its own workspace was ready: its spawn failed. A
-- chat that exists is not refused. Another run of its call created it.
WITH created AS (
	SELECT c.root_chat_id, c.created_at
	FROM chats c
	WHERE c.owner_id = @owner_id::uuid
		AND c.organization_id = @organization_id::uuid
		AND c.created_at > NOW() - INTERVAL '1 hour'
		AND (c.parent_chat_id IS NOT NULL OR c.automation_id IS NOT NULL)
		AND NOT (c.archived AND EXISTS (
			SELECT 1 FROM chat_subagents s
			WHERE s.chat_id = c.id
				AND s.isolation = 'workspace'
				AND s.workspace_id IS NULL
		))
), hits AS (
	SELECT 'root_chat'::text AS scope, c.created_at, @per_root_chat::int AS max_count,
		ROW_NUMBER() OVER (ORDER BY c.created_at DESC) AS newest
	FROM created c
	WHERE c.root_chat_id = sqlc.narg('root_chat_id')::uuid
	UNION ALL
	SELECT 'user'::text, c.created_at, @per_user::int,
		ROW_NUMBER() OVER (ORDER BY c.created_at DESC)
	FROM created c
)
SELECT hits.scope, hits.created_at
FROM hits
WHERE hits.newest = hits.max_count
	AND NOT EXISTS (SELECT 1 FROM chats e WHERE e.id = @chat_id::uuid)
ORDER BY hits.created_at DESC, hits.scope
LIMIT 1;
