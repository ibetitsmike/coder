-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema

CREATE TABLE chat_automation_tool_calls (
    -- The tool call ID of the manage_automations call that created the
    -- automation.
    tool_call_id uuid PRIMARY KEY,
    chat_id uuid NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    -- No foreign key: the row outlives a deleted automation, so a replay of
    -- the call reports the deletion instead of creating it again.
    automation_id uuid NOT NULL,
    -- True when the call's webhook subscribe failed without an answer from
    -- the MCP server, which may have subscribed. A replay of the call then
    -- reports the unknown outcome instead of subscribing again.
    outcome_unknown boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX chat_automation_tool_calls_automation_id_idx ON chat_automation_tool_calls (automation_id);

COMMENT ON TABLE chat_automation_tool_calls IS 'manage_automations calls that created an automation, so that a replayed call returns that automation without creating another.';
