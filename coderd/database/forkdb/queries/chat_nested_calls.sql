-- InsertChatNestedCall records a nested call before its first dispatch. It
-- inserts only for an assistant message of the chat that is not deleted, in
-- a chat of the organization that is not archived. It returns no row when
-- the request ID is recorded already or the message does not qualify, and
-- the caller reads the row to tell the two apart. A bare ON CONFLICT covers
-- both unique constraints, so concurrent retries never fail the insert.
-- name: InsertChatNestedCall :one
INSERT INTO chat_nested_calls (
    request_id, organization_id, chat_id, assistant_message_id, provider_call_id,
    actor_id, agent_id, process_id, tool_id, rewritten_by, input_digest, input,
    result, result_digest, replay_safe, state, lease_owner, lease_expires_at,
    created_at, updated_at, finished_at
)
SELECT
    @request_id::uuid, c.organization_id, c.id, m.id, @provider_call_id::text,
    @actor_id::uuid, sqlc.narg('agent_id')::uuid, @process_id::text, @tool_id::text,
    @rewritten_by::text, @input_digest::bytea, sqlc.narg('input')::jsonb,
    sqlc.narg('result')::jsonb, NULLIF(sqlc.narg('result_digest')::bytea, ''::bytea), @replay_safe::boolean,
    @state::text, sqlc.narg('lease_owner')::uuid, sqlc.narg('lease_expires_at')::timestamptz,
    @now::timestamptz, @now::timestamptz, sqlc.narg('finished_at')::timestamptz
FROM chats c
JOIN chat_messages m ON m.chat_id = c.id
WHERE c.id = @chat_id::uuid
    AND c.organization_id = @organization_id::uuid
    AND NOT c.archived
    AND m.id = @assistant_message_id::bigint
    AND m.role = 'assistant'
    AND NOT m.deleted
ON CONFLICT DO NOTHING
RETURNING *;

-- name: GetChatNestedCall :one
SELECT * FROM chat_nested_calls WHERE request_id = @request_id::uuid AND chat_id = @chat_id::uuid;

-- GetChatNestedCallForUpdate locks the chat row before the call row. A fenced
-- claim locks the chat row FOR UPDATE and then its calls, so every writer
-- takes the locks in the order chat, call, cursor and cannot deadlock. A
-- missing chat or call returns no row.
-- name: GetChatNestedCallForUpdate :one
WITH chat AS (
    SELECT id FROM chats WHERE id = @chat_id::uuid FOR KEY SHARE
)
SELECT chat_nested_calls.*
FROM chat_nested_calls
JOIN chat ON chat.id = chat_nested_calls.chat_id
WHERE chat_nested_calls.request_id = @request_id::uuid
    AND chat_nested_calls.chat_id = @chat_id::uuid
FOR UPDATE OF chat_nested_calls;

-- UpdateChatNestedCall writes the next state of a call that the caller read
-- with GetChatNestedCallForUpdate. It changes the row only while fence still
-- holds the value the caller read, so a writer that lost the call to a
-- takeover gets no row. A takeover passes new_fence = fence + 1.
-- name: UpdateChatNestedCall :one
UPDATE chat_nested_calls
SET
    state = @state::text,
    associations = @associations::jsonb,
    result = sqlc.narg('result')::jsonb,
    result_digest = NULLIF(sqlc.narg('result_digest')::bytea, ''::bytea),
    fence = @new_fence::bigint,
    lease_owner = sqlc.narg('lease_owner')::uuid,
    lease_expires_at = sqlc.narg('lease_expires_at')::timestamptz,
    last_seq = @last_seq::bigint,
    deliveries = @deliveries::integer,
    finished_at = sqlc.narg('finished_at')::timestamptz,
    updated_at = @now::timestamptz
WHERE request_id = @request_id::uuid
    AND chat_id = @chat_id::uuid
    AND fence = @fence::bigint
RETURNING *;

-- RecordChatNestedCallAdmission writes what an open call runs with, under
-- its fence, before the tool runs (fork issue #721). It adds touched_paths
-- to the paths the row has, keeping the first position of each path and the
-- first 64 paths. merged_paths is the count before that cut, so the caller
-- can log it. When rewritten is set it sets rewritten_by and writes the
-- effective input in the same statement. It returns no row when the fence
-- moved or the call finished.
-- name: RecordChatNestedCallAdmission :one
WITH merged AS (
    SELECT n.request_id, n.chat_id, ARRAY(
        SELECT u.p
        FROM unnest(COALESCE(n.touched_paths, '{}'::text[]) || @touched_paths::text[]) WITH ORDINALITY AS u(p, i)
        GROUP BY u.p
        ORDER BY min(u.i)
    )::text[] AS paths
    FROM chat_nested_calls n
    WHERE n.request_id = @request_id::uuid
        AND n.chat_id = @chat_id::uuid
        AND n.fence = @fence::bigint
        AND n.finished_at IS NULL
    FOR UPDATE
), admitted AS (
    UPDATE chat_nested_calls n
    SET rewritten_by = CASE WHEN @rewritten::boolean THEN @rewritten_by::text ELSE n.rewritten_by END,
        touched_paths = CASE WHEN cardinality(merged.paths) = 0 THEN NULL ELSE merged.paths[1:64] END,
        updated_at = @now::timestamptz
    FROM merged
    WHERE n.request_id = merged.request_id
        AND n.chat_id = merged.chat_id
        AND n.fence = @fence::bigint
        AND n.finished_at IS NULL
    RETURNING n.request_id, n.chat_id, cardinality(merged.paths)::integer AS merged_paths
), effective AS (
    INSERT INTO chat_nested_call_effective_inputs (request_id, chat_id, input, input_key_id, input_bytes, created_at)
    SELECT admitted.request_id, admitted.chat_id, sqlc.narg('input')::text, sqlc.narg('input_key_id')::text,
        @input_bytes::integer, @now::timestamptz
    FROM admitted
    WHERE @rewritten::boolean
    ON CONFLICT (request_id) DO UPDATE
    SET input = EXCLUDED.input,
        input_key_id = EXCLUDED.input_key_id,
        input_bytes = EXCLUDED.input_bytes,
        created_at = EXCLUDED.created_at
)
SELECT admitted.request_id, admitted.merged_paths FROM admitted;

-- ClearChatNestedCallRewrite drops the rewrite of an open call under its
-- fence, when a takeover runs the call again from its original input. It
-- returns 0 when the fence moved or the call finished.
-- name: ClearChatNestedCallRewrite :execrows
WITH open_call AS (
    SELECT request_id FROM chat_nested_calls
    WHERE request_id = @request_id::uuid
        AND chat_id = @chat_id::uuid
        AND fence = @fence::bigint
        AND finished_at IS NULL
    FOR UPDATE
), effective AS (
    DELETE FROM chat_nested_call_effective_inputs
    WHERE request_id IN (SELECT request_id FROM open_call)
)
UPDATE chat_nested_calls
SET rewritten_by = '', updated_at = @now::timestamptz
WHERE request_id IN (SELECT request_id FROM open_call);

-- name: GetChatNestedCallEffectiveInput :one
SELECT * FROM chat_nested_call_effective_inputs
WHERE request_id = @request_id::uuid AND chat_id = @chat_id::uuid;

-- AppendChatNestedCallEvent adds one event and takes the next chat_seq of
-- the chat. The cursor row stays locked until the transaction ends, so the
-- events of a chat commit in chat_seq order. It takes a key share lock on
-- the chat row before it takes the cursor row. A fenced claim holds the chat
-- row lock when it appends its event, so both take the two locks in the
-- same order and cannot deadlock.
-- name: AppendChatNestedCallEvent :one
WITH chat AS (
    SELECT id FROM chats WHERE id = @chat_id::uuid FOR KEY SHARE
), cursor AS (
    INSERT INTO chat_nested_call_cursors (chat_id, last_seq)
    SELECT chat.id, 1 FROM chat
    ON CONFLICT (chat_id) DO UPDATE SET last_seq = chat_nested_call_cursors.last_seq + 1
    RETURNING last_seq
)
INSERT INTO chat_nested_call_events (
    chat_id, chat_seq, request_id, seq, state, fence, attempt,
    association_kind, association_id, error, created_at
)
SELECT
    @chat_id::uuid, cursor.last_seq, @request_id::uuid, @seq::bigint, @state::text,
    @fence::bigint, @attempt::integer, @association_kind::text, @association_id::text,
    sqlc.narg('error')::jsonb, @now::timestamptz
FROM cursor
RETURNING *;

-- name: GetChatNestedCallCursor :one
SELECT COALESCE((SELECT last_seq FROM chat_nested_call_cursors WHERE chat_id = @chat_id::uuid), 0)::bigint;

-- ListChatNestedCalls returns the calls of a chat after a page position,
-- without the calls of deleted messages, in the order of their assistant
-- messages and then in start order. The first page passes the zero time and
-- the nil UUID, so its after_message_id is the first message it includes.
-- before_message_id excludes that message and every later one, and 0 leaves
-- the end open. Both bounds are index conditions. The message is a scalar
-- subquery, one primary key lookup per call read: as a join, the planner may
-- merge from the oldest message of every chat.
-- name: ListChatNestedCalls :many
SELECT n.*
FROM chat_nested_calls n
WHERE n.chat_id = @chat_id::uuid
    AND (n.assistant_message_id, n.created_at, n.request_id) > (@after_message_id::bigint, @after_created_at::timestamptz, @after_request_id::uuid)
    AND n.assistant_message_id < COALESCE(NULLIF(@before_message_id::bigint, 0), 9223372036854775807)
    AND (SELECT NOT m.deleted FROM chat_messages m WHERE m.id = n.assistant_message_id AND m.chat_id = n.chat_id)
ORDER BY n.assistant_message_id, n.created_at, n.request_id
LIMIT @limit_count::integer;

-- ListChatNestedCallTouchedPaths returns the touched paths of the nested
-- calls of the given bash calls of a chat, in the order the calls started
-- (fork issue #721). assistant_message_ids and provider_call_ids pair by
-- position. The caller passes the bash calls of the prompt it builds, so the
-- query does not read chat_messages. A call that recorded its paths and then
-- never ran is included, since it may have touched them.
-- name: ListChatNestedCallTouchedPaths :many
SELECT n.touched_paths::text[] AS touched_paths
FROM chat_nested_calls n
JOIN (
    SELECT unnest(@assistant_message_ids::bigint[]) AS assistant_message_id,
        unnest(@provider_call_ids::text[]) AS provider_call_id
) AS b ON n.assistant_message_id = b.assistant_message_id AND n.provider_call_id = b.provider_call_id
WHERE n.chat_id = @chat_id::uuid AND n.touched_paths IS NOT NULL
ORDER BY n.assistant_message_id, n.created_at, n.request_id;

-- ListChatNestedCallEvents returns the events of a chat after a chat_seq,
-- without the events of calls of deleted messages.
-- name: ListChatNestedCallEvents :many
SELECT e.*
FROM chat_nested_call_events e
JOIN chat_nested_calls n ON n.request_id = e.request_id AND n.chat_id = e.chat_id
JOIN chat_messages m ON m.id = n.assistant_message_id AND m.chat_id = n.chat_id
WHERE e.chat_id = @chat_id::uuid AND e.chat_seq > @after_seq::bigint AND NOT m.deleted
ORDER BY e.chat_seq
LIMIT @limit_count::integer;

-- ListChatNestedCallsLeaseExpired returns open calls of every chat whose
-- owner stopped renewing the lease, for the sweep after agent or worker loss.
-- A call whose lease expired at or before now is listed, except a replay
-- safe call that a rerun may still claim: its chat runs and is not archived,
-- its assistant message is not deleted and is the latest assistant message
-- of the chat. Such a call is listed once its lease expired at or before
-- rerun_before, which is the earlier cutoff.
-- name: ListChatNestedCallsLeaseExpired :many
SELECT chat_nested_calls.* FROM chat_nested_calls
JOIN chats c ON c.id = chat_nested_calls.chat_id
WHERE chat_nested_calls.finished_at IS NULL
    AND chat_nested_calls.lease_expires_at <= @now::timestamptz
    AND (
        NOT chat_nested_calls.replay_safe
        OR chat_nested_calls.lease_expires_at <= @rerun_before::timestamptz
        OR c.archived
        OR c.status <> 'running'::chat_status
        OR NOT EXISTS (
            SELECT 1 FROM chat_messages m
            WHERE m.id = chat_nested_calls.assistant_message_id
                AND m.chat_id = chat_nested_calls.chat_id
                AND NOT m.deleted
        )
        OR EXISTS (
            SELECT 1 FROM chat_messages m
            WHERE m.chat_id = chat_nested_calls.chat_id
                AND m.role = 'assistant'
                AND m.id > chat_nested_calls.assistant_message_id
                AND NOT m.deleted
        )
    )
ORDER BY chat_nested_calls.lease_expires_at
LIMIT @limit_count::integer;

-- PurgeChatNestedCallPayloads clears the input and result of calls that
-- finished before the cutoff, in batches. The result keeps only its status
-- and error code, so a late replay of a failed call still fails, and the
-- errors of the calls' events keep only their code. The effective inputs of
-- the calls go. The rows, digests, events, rewritten_by and touched_paths
-- stay, so the replay still finds the binding and a reader of a rewritten
-- call knows its input is gone.
-- name: PurgeChatNestedCallPayloads :execrows
WITH batch AS (
    SELECT request_id FROM chat_nested_calls
    WHERE finished_at < @before::timestamptz AND payload_purged_at IS NULL
    ORDER BY finished_at
    LIMIT @limit_count::integer
    FOR UPDATE
), purged_effective AS (
    DELETE FROM chat_nested_call_effective_inputs
    WHERE request_id IN (SELECT request_id FROM batch)
), purged_events AS (
    UPDATE chat_nested_call_events
    SET error = jsonb_build_object('code', error->'code')
    WHERE request_id IN (SELECT request_id FROM batch) AND error IS NOT NULL
)
UPDATE chat_nested_calls
SET input = NULL,
    result = CASE WHEN result IS NULL THEN NULL ELSE jsonb_strip_nulls(jsonb_build_object(
        'status', result->'status',
        'error', CASE WHEN jsonb_typeof(result->'error') = 'object'
            THEN jsonb_build_object('code', result->'error'->'code') END
    )) END,
    payload_purged_at = now()
WHERE request_id IN (SELECT request_id FROM batch);
