-- ListChatHistoryRows lists the rows that shape the context windows of a
-- chat: the compressed boundary rows, with their content, and the messages
-- that both the user and the model see, with an empty boundary_content.
-- Calls and results of the chat_history and read_chat_transcript tools are
-- left out, because the history tool skips them.
-- name: ListChatHistoryRows :many
SELECT
    id,
    created_at,
    role::text AS role,
    visibility::text AS visibility,
    compressed,
    COALESCE(CASE WHEN compressed THEN content END, '[]'::jsonb)::jsonb AS boundary_content
FROM chat_messages
WHERE chat_id = @chat_id::uuid
    AND deleted = false
    AND (
        compressed
        OR (
            visibility = 'both'
            AND NOT COALESCE(content @> '[{"tool_name": "chat_history"}]'::jsonb, false)
            AND NOT COALESCE(content @> '[{"tool_name": "read_chat_transcript"}]'::jsonb, false)
        )
    )
ORDER BY id;

-- SearchChatHistory returns the newest messages between after_id and
-- before_id, with before_id 0 for no upper bound, whose content holds
-- needle. The caller lowercases needle and escapes it as JSON string text,
-- since the match runs on the stored JSON. left_out_ids excludes the
-- outer results of nested transcript calls before the limit and cursor.
-- name: SearchChatHistory :many
SELECT
    id,
    created_at,
    role::text AS role,
    content,
    content_version
FROM chat_messages
WHERE chat_id = @chat_id::uuid
    AND id > @after_id::bigint
    AND (@before_id::bigint = 0 OR id < @before_id::bigint)
    AND deleted = false
    AND compressed = false
    AND visibility = 'both'
    AND NOT (id = ANY(@left_out_ids::bigint[]))
    AND NOT COALESCE(content @> '[{"tool_name": "chat_history"}]'::jsonb, false)
    AND NOT COALESCE(content @> '[{"tool_name": "read_chat_transcript"}]'::jsonb, false)
    AND strpos(lower(content::text), @needle::text) > 0
ORDER BY id DESC
LIMIT @limit_count::int;

-- ChatHistoryResultRowsToOmit returns the result rows of nested calls that
-- printed an earlier transcript. Each stored tool row holds exactly one
-- result, and a second visibility row exists only for a secret result that
-- these readers do not use, so whole row IDs are sufficient. A call without
-- a result must stop at the next assistant row rather than take the result
-- of a later call that reused its provider call ID.
-- name: ChatHistoryResultRowsToOmit :many
WITH calls AS (
    SELECT DISTINCT n.assistant_message_id, n.provider_call_id
    FROM chat_nested_calls n
    WHERE n.chat_id = @chat_id::uuid
        AND n.tool_id = ANY(@tool_ids::text[])
        AND n.state = 'completed'
        AND n.result->>'status' = 'completed'
        AND EXISTS (
            SELECT 1
            FROM chat_messages assistant
            WHERE assistant.id = n.assistant_message_id
                AND assistant.chat_id = n.chat_id
                AND assistant.role = 'assistant'
                AND assistant.deleted = false
        )
)
SELECT result.id
FROM calls
CROSS JOIN LATERAL (
    SELECT m.id
    FROM chat_messages m
    WHERE m.chat_id = @chat_id::uuid
        AND m.id > calls.assistant_message_id
        AND m.id < COALESCE((
            SELECT next_assistant.id
            FROM chat_messages next_assistant
            WHERE next_assistant.chat_id = @chat_id::uuid
                AND next_assistant.id > calls.assistant_message_id
                AND next_assistant.role = 'assistant'
                AND next_assistant.deleted = false
            ORDER BY next_assistant.id
            LIMIT 1
        ), 9223372036854775807)
        AND m.role = 'tool'
        AND m.visibility = 'both'
        AND m.deleted = false
        AND m.content @> jsonb_build_array(jsonb_build_object(
            'type', 'tool-result',
            'tool_call_id', to_jsonb(calls.provider_call_id)
        ))
    ORDER BY m.id
    LIMIT 1
) AS result;
