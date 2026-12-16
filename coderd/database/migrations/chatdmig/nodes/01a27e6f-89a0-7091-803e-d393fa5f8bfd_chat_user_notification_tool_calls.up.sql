-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema
-- requires: 01a1e3cc-151b-7b20-af52-1914d69f50a6_chat_user_notifications

-- A notify_user call records its tool-call ID with its quota row, so a
-- replay of the call finds the row and neither charges the quota nor sends
-- again. sent_at is set once the notification was enqueued, so a replay can
-- tell a sent call from one whose outcome is unknown. Both stay NULL on
-- wake-up pause notifications and on rows written before this node. The
-- table holds about a day of rows, so the indexes build in a moment.
--
-- A call can replay for as long as its chat exists, so dbpurge keeps the
-- rows of tool calls and the chat delete removes them. The purge index
-- covers only the other rows, so a purge does not read the kept ones.
ALTER TABLE chat_user_notifications
    ADD COLUMN tool_call_id uuid,
    ADD COLUMN sent_at timestamptz;
CREATE UNIQUE INDEX chat_user_notifications_tool_call_id_idx ON chat_user_notifications (tool_call_id)
    WHERE tool_call_id IS NOT NULL;
DROP INDEX chat_user_notifications_created_at_idx;
CREATE INDEX chat_user_notifications_purge_idx ON chat_user_notifications (created_at)
    WHERE tool_call_id IS NULL;
