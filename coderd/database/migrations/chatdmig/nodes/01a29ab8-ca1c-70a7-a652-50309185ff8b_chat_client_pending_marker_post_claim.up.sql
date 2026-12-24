-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema
-- requires: 01a29a4d-9296-7621-ae94-7f92fa379454_chat_client_pending_markers

-- The post claim of a client pending call (fork issue #724). It is NULL
-- until one submission of the call's result claims the call before its
-- post_tool_use hooks run, so no second submission claims it. Nothing sets
-- it yet. The claim is a server generated id, never the nil UUID, and it
-- holds no result, args or secret, so the marker stays unencrypted and
-- `dbcrypt delete` keeps it with the marker. The claim query writes it once
-- and nothing clears it: only the deletes of the marker remove it.
ALTER TABLE chat_client_pending_markers
    ADD COLUMN post_claim_id uuid
        CONSTRAINT chat_client_pending_markers_post_claim_id_check
        CHECK (post_claim_id <> '00000000-0000-0000-0000-000000000000'::uuid);

COMMENT ON COLUMN chat_client_pending_markers.post_claim_id IS 'The server generated id of the submission that claimed the call before its post_tool_use hooks, or NULL while none has. Written once, never cleared.';
