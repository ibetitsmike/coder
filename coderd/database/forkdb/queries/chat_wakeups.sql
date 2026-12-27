-- The organization comes from the chat.
-- name: InsertChatWakeup :one
INSERT INTO chat_wakeups (
    id,
    chat_id,
    organization_id,
    created_by,
    source,
    kind,
    prompt,
    interval_seconds,
    cron,
    timezone,
    status,
    status_reason,
    next_run_at,
    expires_at,
    max_runs,
    created_at,
    updated_at
)
SELECT
    @id,
    c.id,
    c.organization_id,
    @created_by,
    @source,
    @kind,
    @prompt,
    @interval_seconds,
    @cron,
    @timezone,
    @status,
    @status_reason,
    @next_run_at,
    @expires_at,
    @max_runs,
    @created_at,
    @updated_at
FROM chats c
WHERE c.id = @chat_id::uuid
RETURNING *;

-- name: GetChatWakeupByID :one
SELECT * FROM chat_wakeups WHERE id = @id;

-- Locks the wake-up until the transaction ends, so a delivery that starts in
-- between skips it.
-- name: GetChatWakeupByIDForUpdate :one
SELECT * FROM chat_wakeups WHERE id = @id FOR UPDATE;

-- Lists the wake-ups of the chat whose status is in statuses, or every
-- wake-up when statuses is empty.
-- name: ListChatWakeupsByChatID :many
SELECT * FROM chat_wakeups
WHERE chat_id = @chat_id
    AND (COALESCE(cardinality(@statuses::chat_wakeup_status[]), 0) = 0 OR status = ANY(@statuses::chat_wakeup_status[]))
ORDER BY created_at, id;

-- Pauses, resumes, cancels or completes a wake-up. The caller computes
-- next_run_at.
-- name: UpdateChatWakeupStatus :one
UPDATE chat_wakeups
SET
    status = @status,
    status_reason = @status_reason,
    next_run_at = @next_run_at,
    updated_at = @updated_at
WHERE id = @id
RETURNING *;

-- name: CancelChatWakeupsByChatID :many
UPDATE chat_wakeups
SET
    status = 'canceled',
    status_reason = @reason::text,
    next_run_at = NULL,
    updated_at = @updated_at
WHERE chat_id = @chat_id
    AND status IN ('active', 'paused')
RETURNING *;

-- Lists, in one statement, the due wake-ups and the earliest active wake-up
-- that is not due, which sets the timer of the waker. It reads and locks
-- nothing: a delivery locks its wake-up with LockActiveChatWakeup. A wake-up
-- is due when its chat would not queue a new message and either its run time
-- has come or, for an events wake-up before its expiry, it has a child_done
-- watch or a fired pull_request or process watch in
-- chat_wakeup_ready_watches whose last send did not fail. A failed send
-- waits for the run time that the failure set, so it does not repeat at
-- once, and the other watches wait for their run time, which reads them.
-- Output lines of a process watch also wait for the run time while the
-- cool-down after the last message of the wake-up runs.
-- The chats that would queue are the busy and paused chats, and the errored
-- chats with a non-empty queue (chatstate's R, I, A, P and E1 states). With
-- hold_safety_pauses, a chat in the safety pause does not get the message
-- either. The wake-ups of archived chats are always due by their run time, so
-- the waker cancels them. chat_id limits the list to the wake-ups of one chat and to
-- those that watch it as a child. The due rows page by (next_run_at, id)
-- after after_run_at and after_id.
-- name: ListDueChatWakeups :many
WITH candidates AS (
    SELECT cw.id
    FROM chat_wakeups cw
    WHERE cw.status = 'active'
        AND (sqlc.narg('chat_id')::uuid IS NULL OR cw.chat_id = sqlc.narg('chat_id')::uuid)
        AND cw.next_run_at <= @now::timestamptz
    UNION
    SELECT r.wakeup_id
    FROM chat_wakeup_ready_watches r
    JOIN chat_wakeups cw ON cw.id = r.wakeup_id
    JOIN chat_wakeup_watches x ON x.id = r.id
    WHERE cw.kind = 'events'
        AND (cw.expires_at IS NULL OR cw.expires_at > @now::timestamptz)
        AND r.kind IN ('child_done', 'pull_request', 'process')
        AND r.failed_at IS NULL
        -- Output lines wait for the cool-down after the last message of the
        -- wake-up, whose end the wake-up's run time covers.
        AND NOT (
            r.kind = 'process'
            AND COALESCE(x.spec->>'output_pattern', '') <> ''
            AND x.deliveries < COALESCE((x.spec->>'output_max_events')::int, 0)
            AND x.fired_payload->'exit' IS NULL
            AND x.fired_payload->'lost' IS NULL
            AND COALESCE(cw.last_run_at + make_interval(secs => COALESCE((x.spec->>'output_cooldown_seconds')::int, 0)) > @now::timestamptz, false)
        )
        AND (
            sqlc.narg('chat_id')::uuid IS NULL
            OR r.chat_id = sqlc.narg('chat_id')::uuid
            OR r.child_chat_id = sqlc.narg('chat_id')::uuid
        )
),
due AS (
    SELECT cw.id
    FROM candidates d
    JOIN chat_wakeups cw ON cw.id = d.id
    WHERE cw.status = 'active'
        AND (cw.next_run_at, cw.id) > (@after_run_at::timestamptz, @after_id::uuid)
        AND NOT EXISTS (
            SELECT 1
            FROM chats c
            WHERE c.id = cw.chat_id
                AND NOT c.archived
                AND (
                    c.status IN ('running', 'interrupting', 'requires_action', 'paused')
                    OR (
                        c.status = 'error'
                        AND EXISTS (SELECT 1 FROM chat_queued_messages q WHERE q.chat_id = c.id)
                    )
                    -- chatSafetyPaused in Go. Nothing holds a workflow step.
                    OR (
                        @hold_safety_pauses::boolean
                        AND c.status = 'error'
                        AND c.last_error->>'kind' = 'safety_pause'
                        AND (c.parent_chat_id IS NULL OR COALESCE(c.labels->>'coder_workflow_run', '') = '')
                    )
                )
        )
    ORDER BY cw.next_run_at, cw.id
    LIMIT @limit_count::int
),
upcoming AS (
    SELECT cw.id
    FROM chat_wakeups cw
    WHERE cw.status = 'active'
        AND (sqlc.narg('chat_id')::uuid IS NULL OR cw.chat_id = sqlc.narg('chat_id')::uuid)
        AND cw.next_run_at > @now::timestamptz
        AND cw.id NOT IN (SELECT id FROM due)
    ORDER BY cw.next_run_at, cw.id
    LIMIT 1
)
SELECT sqlc.embed(w), l.due::boolean AS due
FROM (
    SELECT id, true AS due FROM due
    UNION ALL
    SELECT id, false AS due FROM upcoming
) l
JOIN chat_wakeups w ON w.id = l.id
ORDER BY w.next_run_at, w.id;

-- Lists the paused wake-ups whose status_reason is in reasons, by id after
-- after_id, for the resumer of capped wake-ups.
-- name: ListPausedChatWakeupsByReasons :many
SELECT * FROM chat_wakeups
WHERE status = 'paused'
    AND status_reason = ANY(@reasons::text[])
    AND id > @after_id::uuid
ORDER BY id
LIMIT @limit_count::int;

-- Locks an active wake-up for its delivery. SKIP LOCKED returns no row while
-- another transaction holds the wake-up, which then decides it.
-- name: LockActiveChatWakeup :one
SELECT * FROM chat_wakeups WHERE id = @id AND status = 'active' FOR UPDATE SKIP LOCKED;

-- Records how a delivery of a wake-up locked by LockActiveChatWakeup ended.
-- name: UpdateChatWakeupRun :one
UPDATE chat_wakeups
SET
    next_run_at = @next_run_at,
    status = @status,
    status_reason = @status_reason,
    run_count = run_count + @run_count_delta::int,
    last_run_at = COALESCE(sqlc.narg('last_run_at')::timestamptz, last_run_at),
    updated_at = @updated_at
WHERE id = @id
RETURNING *;

-- Returns no row when the run of this occurrence already exists. The chat and
-- organization come from the wake-up, so a run always counts against the
-- chat that owns it.
-- name: InsertChatWakeupRun :one
INSERT INTO chat_wakeup_runs (
    id,
    wakeup_id,
    chat_id,
    organization_id,
    run_key,
    status,
    error,
    created_at,
    updated_at
)
SELECT
    @id,
    w.id,
    w.chat_id,
    w.organization_id,
    @run_key,
    @status,
    @error,
    @created_at,
    @updated_at
FROM chat_wakeups w
WHERE w.id = @wakeup_id::uuid
ON CONFLICT (wakeup_id, run_key) DO NOTHING
RETURNING *;

-- Sums the delivered runs of the chat and of its organization in the hour
-- buckets from since on.
-- name: SumChatWakeupRunCountsSince :one
SELECT
    (SELECT COALESCE(SUM(runs), 0) FROM chat_wakeup_run_counts
        WHERE chat_id = @chat_id::uuid AND hour >= @since::timestamptz)::bigint AS chat_runs,
    (SELECT COALESCE(SUM(runs), 0) FROM chat_wakeup_run_counts
        WHERE organization_id = @organization_id::uuid AND hour >= @since::timestamptz)::bigint AS organization_runs;

-- Deletes the run counts older than 7 days, on the database clock. The caps
-- read only the last 24 hours.
-- name: DeleteOldChatWakeupRunCounts :execrows
DELETE FROM chat_wakeup_run_counts WHERE hour < now() - interval '7 days';

-- Deletes a batch of completed and canceled wake-ups that changed last more
-- than 30 days ago, on the database clock. Their watches cascade; their runs
-- keep counting toward the caps with a NULL wakeup_id. The DELETE repeats the
-- filter, so a wake-up updated while the DELETE waits for its lock stays.
-- name: DeleteOldChatWakeups :execrows
WITH old AS (
    SELECT id
    FROM chat_wakeups
    WHERE status IN ('completed', 'canceled')
        AND updated_at < now() - interval '30 days'
    ORDER BY updated_at
    LIMIT @limit_count::int
)
DELETE FROM chat_wakeups
USING old
WHERE chat_wakeups.id = old.id
    AND chat_wakeups.status IN ('completed', 'canceled')
    AND chat_wakeups.updated_at < now() - interval '30 days';

-- Deleted messages count too: they were paid for. Messages without a price
-- have a NULL cost and count as zero.
-- name: SumChatCostMicrosSince :one
SELECT COALESCE(SUM(total_cost_micros), 0)::bigint
FROM chat_messages
WHERE chat_id = @chat_id::uuid
    AND created_at >= @since::timestamptz
    AND total_cost_micros IS NOT NULL;

-- Sums the spend since since of the chats of the organization that have a
-- delivered wake-up run in an hour bucket from runs_since on, so chats that
-- only humans drive do not count.
-- name: SumOrganizationWakeupChatCostMicrosSince :one
SELECT COALESCE(SUM(cm.total_cost_micros), 0)::bigint
FROM chat_messages cm
WHERE cm.chat_id IN (
        SELECT DISTINCT u.chat_id
        FROM chat_wakeup_run_counts u
        WHERE u.organization_id = @organization_id::uuid
            AND u.hour >= @runs_since::timestamptz
    )
    AND cm.created_at >= @since::timestamptz
    AND cm.total_cost_micros IS NOT NULL;
