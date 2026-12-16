-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema
-- requires: 01a1e3cc-151b-7b20-af52-1914d69f50a6_chat_user_notifications

-- A notify_user call records its tool-call ID with its quota row, so a
-- replay of the call finds the row and neither charges the quota nor sends
-- again. sent_at is set once the notification was enqueued, so a replay of a
-- call that stopped before the send sends it. Both stay NULL on wake-up pause
-- notifications and on rows written before this node. The table holds about
-- a day of rows, so the index builds in a moment.
ALTER TABLE chat_user_notifications
    ADD COLUMN tool_call_id uuid,
    ADD COLUMN sent_at timestamptz;
CREATE UNIQUE INDEX chat_user_notifications_tool_call_id_idx ON chat_user_notifications (tool_call_id)
    WHERE tool_call_id IS NOT NULL;
