-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema
-- requires: 01a28fa0-8f0e-73b7-80a3-69cbaaa0c422_chat_nested_calls

-- The durable pending state of a `bash` call that the preflight admitted as
-- a client control action (fork issue #724). The assistant message keeps the
-- bash call as the model sent it. This row records the dynamic tool the
-- client runs and the effective input after any rewrite, so the pending call
-- survives a restart without running the hooks again. A row never adds or
-- changes a chat message, so it leaves history_version, snapshot_version and
-- message revisions as they are.
CREATE TABLE chat_client_pending_calls (
    chat_id uuid NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    -- The assistant message that holds the bash call. Edit and truncate only
    -- mark messages deleted, so readers hide the rows of deleted messages.
    assistant_message_id bigint NOT NULL REFERENCES chat_messages(id) ON DELETE CASCADE,
    provider_call_id text NOT NULL CHECK (octet_length(provider_call_id) BETWEEN 1 AND 256),
    tool_name text NOT NULL CHECK (octet_length(tool_name) BETWEEN 1 AND 256),
    -- The effective input as the exact JSON bytes the client gets. It is
    -- text, not jsonb, so the bytes are not normalized. Encrypted by dbcrypt
    -- when args_key_id is set.
    args text NOT NULL,
    args_key_id text REFERENCES dbcrypt_keys(active_key_digest),
    -- sha256 of the bash input of the persisted call, so a reader can tell
    -- that the row belongs to the call the message holds.
    original_input_digest bytea NOT NULL CHECK (octet_length(original_input_digest) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    -- Plaintext must be a JSON object of at most 256 KiB. The json cast
    -- only validates the syntax, so it accepts every valid JSON object,
    -- including escaped U+0000 and numbers outside the numeric range,
    -- which jsonb rejects. Ciphertext is only bounded, with room for the
    -- encoding. CASE keeps the cast away from ciphertext.
    CHECK (CASE WHEN args_key_id IS NULL
        THEN octet_length(args) <= 262144 AND json_typeof(args::json) = 'object'
        ELSE octet_length(args) BETWEEN 1 AND 524288 END),
    PRIMARY KEY (chat_id, assistant_message_id, provider_call_id),
    -- A client control action must be the only tool call of its step, so an
    -- assistant message holds at most one pending row.
    UNIQUE (assistant_message_id)
);

COMMENT ON TABLE chat_client_pending_calls IS 'Pending client control actions: the dynamic tool and effective input of a bash call that the client runs. Never written to chat messages.';
COMMENT ON COLUMN chat_client_pending_calls.args IS 'The exact JSON bytes of the effective input. Encrypted by dbcrypt when args_key_id is set.';
COMMENT ON COLUMN chat_client_pending_calls.original_input_digest IS 'sha256 of the bash input of the persisted call.';
