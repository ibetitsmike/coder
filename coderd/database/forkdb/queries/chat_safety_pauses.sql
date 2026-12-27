-- name: InsertChatSafetyPause :exec
INSERT INTO chat_safety_pauses (chat_id, rule, tool_name, repeats, threshold)
VALUES (@chat_id, @rule, @tool_name, @repeats, @threshold);

-- name: EndChatSafetyPause :exec
UPDATE chat_safety_pauses
SET ended_at = now(), end_reason = @end_reason::text
WHERE chat_id = @chat_id AND ended_at IS NULL;
