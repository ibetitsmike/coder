-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema

-- The workspaces that chats create (fork issue #609). No other row says which
-- chat created a workspace: chats.workspace_id is only the current binding.
-- The creation limits count these rows. Each insert deletes the owner's rows
-- that are older than a day.
CREATE TABLE chat_workspace_creations (
    workspace_id uuid PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
    organization_id uuid NOT NULL,
    owner_id uuid NOT NULL,
    -- No foreign key: its check would lock the root chat after the creating
    -- chat, against the lock order of a chat family.
    root_chat_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX chat_workspace_creations_owner_idx ON chat_workspace_creations (owner_id, organization_id, created_at);

COMMENT ON TABLE chat_workspace_creations IS 'Workspaces that chats created in the last day. The creation limits count them.';
