-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema
-- requires: 01a27e6f-89a0-7091-803e-d393fa5f8bfd_chat_user_notification_tool_calls

-- The journal of nested tool calls that `coder tool call` makes from inside
-- one bash call (fork issue #720). It sits beside the transcript: a nested
-- call never adds a chat message or changes history_version, and the
-- provider sees only the outer bash call.
--
-- A call is keyed by the request ID that the CLI assigns before the first
-- dispatch. The row binds that ID to its chat, assistant message, outer
-- provider call, actor, tool and input digest, so a retry with the same ID
-- cannot change what runs, and two identical calls stay two rows.
CREATE TABLE chat_nested_calls (
    request_id uuid PRIMARY KEY,
    organization_id uuid NOT NULL,
    chat_id uuid NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    -- The assistant message that holds the outer bash call. Edit and
    -- truncate only mark messages deleted, so the journal keeps the calls
    -- and readers hide those of deleted messages.
    assistant_message_id bigint NOT NULL,
    provider_call_id text NOT NULL CHECK (octet_length(provider_call_id) BETWEEN 1 AND 256),
    -- Server-set source identity: the actor of the grant, and the agent and
    -- process of the bash command.
    actor_id uuid NOT NULL,
    agent_id uuid,
    process_id text NOT NULL DEFAULT '' CHECK (octet_length(process_id) <= 256),
    tool_id text NOT NULL CHECK (octet_length(tool_id) BETWEEN 1 AND 512),
    rewritten_by text NOT NULL DEFAULT '' CHECK (octet_length(rewritten_by) <= 256),
    -- sha256 of the request ID and the raw input, so the binding holds after
    -- redaction and after the payload purge.
    input_digest bytea NOT NULL CHECK (octet_length(input_digest) = 32),
    -- The input and result as stored: redacted and bounded before the write.
    -- dbpurge clears the input of old finished calls and their result but
    -- its status and error code, keeps only the code of their event errors,
    -- and sets payload_purged_at.
    input jsonb CHECK (octet_length(input::text) <= 262144),
    result jsonb CHECK (octet_length(result::text) <= 1048576),
    result_digest bytea CHECK (octet_length(result_digest) = 32),
    -- Whether running the call twice is safe, from the tool's declaration
    -- when the call started. A lost call that is not safe ends uncertain.
    replay_safe boolean NOT NULL,
    state text NOT NULL CHECK (state IN ('started', 'associated', 'completed', 'denied', 'canceled', 'uncertain')),
    -- The children, runs and processes the call created, at most 16.
    associations jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(associations) = 'array' AND jsonb_array_length(associations) <= 16),
    -- fence grows on each takeover. A write from an older fence fails, so a
    -- stale worker cannot record a result over the new owner.
    fence bigint NOT NULL DEFAULT 1 CHECK (fence >= 1),
    lease_owner uuid,
    lease_expires_at timestamptz,
    -- The seq of the call's last event.
    last_seq bigint NOT NULL DEFAULT 1,
    deliveries integer NOT NULL DEFAULT 0 CHECK (deliveries >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,
    payload_purged_at timestamptz,
    CHECK ((finished_at IS NULL) = (state IN ('started', 'associated'))),
    -- The target of the events' foreign key, so an event cannot name the
    -- call of another chat.
    UNIQUE (request_id, chat_id)
);

CREATE INDEX chat_nested_calls_chat_id_idx ON chat_nested_calls (chat_id, created_at, request_id);
CREATE INDEX chat_nested_calls_open_lease_idx ON chat_nested_calls (lease_expires_at)
    WHERE finished_at IS NULL;
CREATE INDEX chat_nested_calls_purge_idx ON chat_nested_calls (finished_at)
    WHERE finished_at IS NOT NULL AND payload_purged_at IS NULL;

-- The ordered events of the calls of a chat. chat_seq orders the events of
-- the chat for the live stream, and seq counts the events of one call from
-- 1, so a reader can drop a duplicate or a reordered event.
CREATE TABLE chat_nested_call_events (
    chat_id uuid NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    chat_seq bigint NOT NULL,
    request_id uuid NOT NULL,
    seq bigint NOT NULL CHECK (seq >= 1),
    state text NOT NULL CHECK (state IN ('started', 'associated', 'delivery', 'completed', 'denied', 'canceled', 'uncertain')),
    fence bigint NOT NULL,
    attempt integer NOT NULL DEFAULT 0,
    association_kind text NOT NULL DEFAULT '' CHECK (octet_length(association_kind) <= 64),
    association_id text NOT NULL DEFAULT '' CHECK (octet_length(association_id) <= 256),
    error jsonb CHECK (octet_length(error::text) <= 8192),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (chat_id, chat_seq),
    UNIQUE (request_id, seq),
    FOREIGN KEY (request_id, chat_id) REFERENCES chat_nested_calls(request_id, chat_id) ON DELETE CASCADE
);

-- The last chat_seq of each chat. A write takes the row lock, so events of
-- a chat commit in chat_seq order and a stream cursor never skips one.
CREATE TABLE chat_nested_call_cursors (
    chat_id uuid PRIMARY KEY REFERENCES chats(id) ON DELETE CASCADE,
    last_seq bigint NOT NULL
);

COMMENT ON TABLE chat_nested_calls IS 'Nested tool calls made through coder tool call inside a bash call, apart from the transcript.';
COMMENT ON TABLE chat_nested_call_events IS 'Ordered events of nested tool calls, for the live stream and replay.';
COMMENT ON TABLE chat_nested_call_cursors IS 'The last event sequence of each chat''s nested call journal.';
