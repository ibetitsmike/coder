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
