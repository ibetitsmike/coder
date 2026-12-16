-- Records a notify_user call that passed the hourly limit of its chat, or a
-- wake-up pause notification sent about it.
-- name: InsertChatUserNotification :exec
INSERT INTO chat_user_notifications (chat_id, created_at)
VALUES (@chat_id, @created_at);

-- Returns the record of a notify_user call by its tool-call ID, so a replay
-- of the call finds what the first run did.
-- name: GetChatUserNotificationByToolCallID :one
SELECT *
FROM chat_user_notifications
WHERE tool_call_id = @tool_call_id::uuid;

-- Records a notify_user call that passed the hourly limit of its chat, under
-- its tool-call ID. It inserts nothing when the call already has a record.
-- name: InsertChatUserNotificationForToolCall :execrows
INSERT INTO chat_user_notifications (chat_id, created_at, tool_call_id)
VALUES (@chat_id, @created_at, @tool_call_id::uuid)
ON CONFLICT (tool_call_id) WHERE tool_call_id IS NOT NULL DO NOTHING;

-- Marks the notify_user call of a tool-call ID as sent.
-- name: MarkChatUserNotificationSent :exec
UPDATE chat_user_notifications
SET sent_at = @sent_at::timestamptz
WHERE tool_call_id = @tool_call_id::uuid;

-- Counts the notifications of a chat since a time, for the hourly limit.
-- name: CountChatUserNotificationsSince :one
SELECT COUNT(*)
FROM chat_user_notifications
WHERE chat_id = @chat_id
    AND created_at >= @since::timestamptz;

-- Deletes at most @limit_count rows older than a day, on the database clock.
-- The hourly limit never reads them. A row of a notify_user call stays until
-- its chat is deleted, because the call can replay for as long as the chat
-- exists, and a replay that finds no row sends again.
-- name: DeleteOldChatUserNotifications :execrows
DELETE FROM chat_user_notifications
WHERE id = ANY(ARRAY(
    SELECT id
    FROM chat_user_notifications
    WHERE created_at < now() - interval '1 day'
        AND tool_call_id IS NULL
    ORDER BY created_at
    LIMIT @limit_count::int
));
