-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema

-- The safety pauses of chats (fork issue #609). The status and the last error
-- of the chat say whether it is paused. A row only holds the details.
CREATE TABLE chat_safety_pauses (
    chat_id uuid NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    paused_at timestamptz NOT NULL DEFAULT now(),
    rule text NOT NULL,
    tool_name text NOT NULL,
    repeats integer NOT NULL,
    threshold integer NOT NULL,
    ended_at timestamptz,
    end_reason text CHECK (end_reason IN ('continued', 'edited', 'cleared', 'replaced')),
    PRIMARY KEY (chat_id, paused_at),
    CHECK ((ended_at IS NULL) = (end_reason IS NULL))
);

CREATE UNIQUE INDEX chat_safety_pauses_open_idx ON chat_safety_pauses (chat_id) WHERE ended_at IS NULL;

COMMENT ON TABLE chat_safety_pauses IS 'When and why the fork-runaway-guard experiment paused a chat, and how the pause ended.';
