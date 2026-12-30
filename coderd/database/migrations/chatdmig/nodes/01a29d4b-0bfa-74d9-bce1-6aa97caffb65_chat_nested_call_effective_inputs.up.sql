-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema
-- requires: 01a28fa0-8f0e-73b7-80a3-69cbaaa0c422_chat_nested_calls

-- The admission record of a nested call (fork issue #721): what the call
-- ran with after its pre_tool_use hooks, written under the call's fence
-- before the tool runs. Nothing writes it until #729 switches the path on.

-- The paths a nested call of a built-in file tool reads, writes or edits,
-- from its effective input, for the scoped rules of a later turn. NULL when
-- the call touches no file. Server-only: no API returns it, and the payload
-- purge keeps it, like rewritten_by. The writer bounds it to 64 paths of at
-- most 4096 bytes each.
ALTER TABLE chat_nested_calls
    ADD COLUMN touched_paths text[]
        CONSTRAINT chat_nested_calls_touched_paths_check
        CHECK (cardinality(touched_paths) BETWEEN 1 AND 64
            AND array_position(touched_paths, NULL) IS NULL
            AND array_position(touched_paths, '') IS NULL
            AND octet_length(array_to_string(touched_paths, '')) <= 262144);

COMMENT ON COLUMN chat_nested_calls.touched_paths IS 'Paths a built-in file tool call touches, from its effective input, or NULL. Server-only, kept by the payload purge.';

-- The effective input of a nested call that a pre_tool_use hook rewrote, as
-- the exact JSON bytes the tool ran with. chat_nested_calls.input keeps the
-- redacted input the CLI sent, so this is the only exact copy. A call that
-- no hook rewrote has no row. The input is text, not jsonb, so the bytes are
-- not normalized, and dbcrypt encrypts it when input_key_id is set. An input
-- over 256 KiB is not stored: input is NULL and input_bytes says how large
-- it was, so no reader takes a cut copy for the whole. The payload purge and
-- `dbcrypt delete` remove the row, and a reader of a rewritten call with no
-- row knows the input is gone.
CREATE TABLE chat_nested_call_effective_inputs (
    request_id uuid PRIMARY KEY,
    chat_id uuid NOT NULL,
    input text,
    input_key_id text REFERENCES dbcrypt_keys(active_key_digest),
    -- The length of the plaintext input in bytes.
    input_bytes integer NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (request_id, chat_id) REFERENCES chat_nested_calls(request_id, chat_id) ON DELETE CASCADE,
    -- Plaintext must be a JSON object of at most 256 KiB, whose length is
    -- input_bytes. The json cast only validates the syntax, like
    -- chat_client_pending_calls.args. Ciphertext is only bounded, with room
    -- for the encoding. CASE keeps the cast away from ciphertext.
    CONSTRAINT chat_nested_call_effective_inputs_input_check CHECK (CASE
        WHEN input IS NULL THEN input_key_id IS NULL AND input_bytes > 262144
        WHEN input_key_id IS NULL THEN input_bytes = octet_length(input) AND input_bytes <= 262144
            AND json_typeof(input::json) = 'object'
        ELSE octet_length(input) BETWEEN 1 AND 524288 AND input_bytes BETWEEN 2 AND 262144 END)
);

COMMENT ON TABLE chat_nested_call_effective_inputs IS 'The exact effective input of nested calls that a pre_tool_use hook rewrote. Server-only, never returned by the API.';
COMMENT ON COLUMN chat_nested_call_effective_inputs.input IS 'The exact JSON bytes the tool ran with, NULL when over 256 KiB. Encrypted by dbcrypt when input_key_id is set.';
COMMENT ON COLUMN chat_nested_call_effective_inputs.input_bytes IS 'The length of the plaintext input in bytes, set when input is NULL too.';
