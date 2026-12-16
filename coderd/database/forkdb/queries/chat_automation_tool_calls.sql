-- Returns the automation that a manage_automations call created, by the
-- call's tool-call ID, so a replay of the call finds what the first run did.
-- name: GetChatAutomationToolCall :one
SELECT *
FROM chat_automation_tool_calls
WHERE chat_id = @chat_id::uuid
    AND tool_call_id = @tool_call_id::uuid;

-- Records the automation that a manage_automations call created. It inserts
-- nothing when the call already has a record.
-- name: InsertChatAutomationToolCall :execrows
INSERT INTO chat_automation_tool_calls (tool_call_id, chat_id, automation_id)
VALUES (@tool_call_id::uuid, @chat_id::uuid, @automation_id::uuid)
ON CONFLICT (tool_call_id) DO NOTHING;

-- Forgets the call that created an automation whose subscribe the MCP server
-- refused, so a replay of the call may subscribe again.
-- name: DeleteChatAutomationToolCallsByAutomationID :exec
DELETE FROM chat_automation_tool_calls
WHERE chat_id = @chat_id::uuid
    AND automation_id = @automation_id::uuid;

-- Marks the call that created an automation whose subscribe failed without an
-- answer from the MCP server, so a replay of the call reports the unknown
-- outcome instead of subscribing again.
-- name: MarkChatAutomationToolCallOutcomeUnknown :exec
UPDATE chat_automation_tool_calls
SET outcome_unknown = true
WHERE chat_id = @chat_id::uuid
    AND automation_id = @automation_id::uuid;
