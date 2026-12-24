-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema
-- requires: 01a2992d-e304-707a-b2d3-b580c944711f_chat_client_pending_calls

-- The durable marker of a client control action (fork issue #724). It
-- records that an assistant message holds a pending client call, apart from
-- the pending payload in chat_client_pending_calls. It holds no tool name,
-- no input and no secret, so it is never encrypted, and `dbcrypt delete`
-- leaves it in place when it removes the encrypted payload. A reader that
-- finds a marker without a payload knows the payload is gone, and does not
-- mistake the bash call for an ordinary one. A marker never adds or changes
-- a chat message, so it leaves history_version, snapshot_version and message
-- revisions as they are.
CREATE TABLE chat_client_pending_markers (
    chat_id uuid NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    -- The assistant message that holds the bash call. Edit and truncate only
    -- mark messages deleted, so readers hide the markers of deleted messages.
    assistant_message_id bigint NOT NULL REFERENCES chat_messages(id) ON DELETE CASCADE,
    provider_call_id text NOT NULL CHECK (octet_length(provider_call_id) BETWEEN 1 AND 256),
    -- sha256 of the bash input of the persisted call, as in the pending row.
    original_input_digest bytea NOT NULL CHECK (octet_length(original_input_digest) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    -- No foreign key to chat_client_pending_calls: the marker outlives the
    -- payload on purpose.
    PRIMARY KEY (chat_id, assistant_message_id, provider_call_id),
    -- An assistant message holds at most one pending client call.
    UNIQUE (assistant_message_id)
);

COMMENT ON TABLE chat_client_pending_markers IS 'Markers of pending client control actions. Not encrypted. Hold no tool name or input, and survive dbcrypt delete.';
COMMENT ON COLUMN chat_client_pending_markers.original_input_digest IS 'sha256 of the bash input of the persisted call.';
