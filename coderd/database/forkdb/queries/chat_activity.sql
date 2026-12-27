-- name: GetChatActivityByChatIDs :many
-- Returns what each chat in @chat_ids waits for. A chat that waits for nothing
-- has no row. background_commands counts the processes that an active wake-up
-- of the chat watches and that did not end. waits_for_events is true with any
-- undelivered watch of an active wake-up, as in chat_wakeup_ready_watches.
-- asks_question is true while the user did not answer the chat's question.
WITH waits AS (
    SELECT x.chat_id,
        COUNT(DISTINCT x.process_id) FILTER (
            WHERE x.fired_payload->'exit' IS NULL
                AND x.fired_payload->'lost' IS NULL
        ) AS background_commands
    FROM chat_wakeup_watches x
    JOIN chat_wakeups w ON w.id = x.wakeup_id
    WHERE x.chat_id = ANY(@chat_ids::uuid[])
        AND x.delivered_at IS NULL
        AND w.status = 'active'
    GROUP BY x.chat_id
),
asks AS (
    SELECT q.chat_id
    FROM chat_descendant_questions q
    WHERE q.chat_id = ANY(@chat_ids::uuid[])
        AND q.answered_at IS NULL
)
SELECT
    COALESCE(waits.chat_id, asks.chat_id)::uuid AS chat_id,
    COALESCE(waits.background_commands, 0)::bigint AS background_commands,
    (waits.chat_id IS NOT NULL)::boolean AS waits_for_events,
    (asks.chat_id IS NOT NULL)::boolean AS asks_question
FROM waits
FULL JOIN asks ON asks.chat_id = waits.chat_id;

-- name: GetChatFamilyActivity :many
-- Returns the family of @chat_id, its root first, with the columns of
-- GetChatActivityByChatIDs for each chat, in one snapshot. It holds only chats
-- of the root's owner, and a chat of another owner or an archived chat hides
-- the chats below it. read_at is now(), which Postgres sets before it takes
-- the snapshot; statement_timestamp() can come after. So outside a
-- transaction, a read that starts after the commit of a change has a later
-- read_at than every read that missed it.
WITH RECURSIVE family AS (
    SELECT c.id, c.parent_chat_id, c.owner_id, c.status, c.archived, 0 AS depth
    FROM chats c
    WHERE c.id = (SELECT COALESCE(x.root_chat_id, x.parent_chat_id, x.id) FROM chats x WHERE x.id = @chat_id::uuid)
    UNION ALL
    SELECT c.id, c.parent_chat_id, c.owner_id, c.status, c.archived, family.depth + 1
    FROM family
    JOIN chats c ON c.parent_chat_id = family.id AND c.owner_id = family.owner_id
    WHERE NOT family.archived AND family.depth < 64
)
SELECT
    family.id AS chat_id, family.parent_chat_id, family.owner_id, family.status, family.archived,
    COALESCE(waits.background_commands, 0)::bigint AS background_commands,
    COALESCE(waits.watches > 0, false)::boolean AS waits_for_events,
    EXISTS (
        SELECT 1 FROM chat_descendant_questions q WHERE q.chat_id = family.id AND q.answered_at IS NULL
    )::boolean AS asks_question,
    now()::timestamptz AS read_at
FROM family
LEFT JOIN LATERAL (
    SELECT COUNT(*) AS watches,
        COUNT(DISTINCT x.process_id) FILTER (
            WHERE x.fired_payload->'exit' IS NULL
                AND x.fired_payload->'lost' IS NULL
        ) AS background_commands
    FROM chat_wakeup_watches x
    JOIN chat_wakeups w ON w.id = x.wakeup_id
    WHERE x.chat_id = family.id
        AND x.delivered_at IS NULL
        AND w.status = 'active'
) waits ON true
ORDER BY family.depth;
