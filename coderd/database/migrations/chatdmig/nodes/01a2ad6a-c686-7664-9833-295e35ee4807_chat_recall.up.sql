-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema

-- The recall index of the fork-chat-recall experiment: excerpts of a user's
-- own top-level chats with an embedding each, so a later chat can find them.
-- Everything here is derived from chat_messages and can be rebuilt.

-- The embedding model of an organization. Its chats are indexed only while it
-- has a row.
CREATE TABLE chat_recall_settings (
    organization_id uuid PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    ai_provider_id uuid NOT NULL REFERENCES ai_providers(id) ON DELETE CASCADE,
    embedding_model text NOT NULL CHECK (embedding_model <> '' AND length(embedding_model) <= 200),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- What the indexer has read of each chat.
CREATE TABLE chat_recall_cursors (
    chat_id uuid PRIMARY KEY REFERENCES chats(id) ON DELETE CASCADE,
    -- chats.history_version at the start of the last full pass, or -1.
    history_version bigint NOT NULL DEFAULT -1,
    -- The provider and the model of the last full pass. Two providers can serve
    -- different models under one name.
    ai_provider_id uuid,
    embedding_model text NOT NULL DEFAULT '',
    -- The earliest time of the next pass. While a pass runs, the end of its
    -- lease, which also identifies the pass.
    next_run_at timestamptz NOT NULL DEFAULT now(),
    -- Failed passes since the last full one.
    attempts integer NOT NULL DEFAULT 0,
    -- The user took the chat out of the index. The row stays when the
    -- organization turns recall off, so turning it on again keeps the chat out.
    removed boolean NOT NULL DEFAULT false
);
CREATE INDEX chat_recall_cursors_next_run_idx ON chat_recall_cursors (next_run_at);

-- Excerpts of a chat. The IDs of a chat's excerpts follow the conversation.
-- The owner is the owner of the chat, never a column here.
CREATE TABLE chat_recall_chunks (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    chat_id uuid NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    -- The messages the excerpt holds text of, in order.
    message_ids bigint[] NOT NULL CHECK (cardinality(message_ids) > 0),
    -- The piece of the first message that the excerpt starts with. A long
    -- message is cut into pieces.
    first_piece integer NOT NULL,
    -- When the session of the excerpt started. Excerpts of a chat with the
    -- same value belong to one session.
    session_started_at timestamptz NOT NULL,
    started_at timestamptz NOT NULL,
    ended_at timestamptz NOT NULL,
    content text NOT NULL,
    -- A unit vector of little-endian float32 values.
    embedding bytea NOT NULL,
    ai_provider_id uuid NOT NULL,
    embedding_model text NOT NULL
);
CREATE INDEX chat_recall_chunks_chat_idx ON chat_recall_chunks (chat_id, id);
