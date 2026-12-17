-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema

CREATE TABLE chat_organization_staged_file_policies (
    organization_id uuid PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    max_file_bytes bigint CHECK (max_file_bytes BETWEEN 1 AND 104857600),
    max_chat_bytes bigint CHECK (max_chat_bytes >= 1),
    max_chat_files integer CHECK (max_chat_files >= 1),
    max_organization_bytes bigint CHECK (max_organization_bytes >= 1),
    retention_seconds integer CHECK (retention_seconds BETWEEN 3600 AND 604800),
    allowed_media_types text[] NOT NULL DEFAULT '{}',
    blocked_media_types text[] NOT NULL DEFAULT '{}',
    updated_at timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE chat_organization_staged_file_policies IS 'Staged chat attachment limits of an organization. A NULL limit uses the built-in default.';

CREATE TABLE chat_staged_files (
    id uuid PRIMARY KEY,
    chat_id uuid NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    owner_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    name text NOT NULL CHECK (name <> ''),
    media_type text NOT NULL,
    size_bytes bigint NOT NULL CHECK (size_bytes BETWEEN 0 AND 104857600),
    received_bytes bigint NOT NULL DEFAULT 0,
    sha256 bytea,
    state text NOT NULL DEFAULT 'uploading' CHECK (state IN ('uploading', 'staged', 'pending', 'delivering', 'delivered', 'failed')),
    message_id bigint REFERENCES chat_messages(id) ON DELETE CASCADE,
    target_workspace_id uuid,
    attempt_id uuid,
    lease_expires_at timestamptz,
    attempts integer NOT NULL DEFAULT 0,
    error text NOT NULL DEFAULT '',
    delivered_workspace_id uuid,
    delivered_agent_id uuid,
    delivered_path text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    CHECK (received_bytes BETWEEN 0 AND size_bytes),
    CHECK (state <> 'delivering' OR (attempt_id IS NOT NULL AND lease_expires_at IS NOT NULL))
);

COMMENT ON TABLE chat_staged_files IS 'Chat attachments held by the server until the chat has a workspace. size_bytes is reserved against the quota from the start of the upload. Every state but delivered holds its bytes.';

CREATE INDEX chat_staged_files_chat_id_idx ON chat_staged_files (chat_id, created_at);
CREATE INDEX chat_staged_files_held_organization_idx ON chat_staged_files (organization_id) WHERE state <> 'delivered';
CREATE INDEX chat_staged_files_expires_at_idx ON chat_staged_files (expires_at);
CREATE INDEX chat_staged_files_uploading_idx ON chat_staged_files (updated_at) WHERE state = 'uploading';
CREATE INDEX chat_staged_files_deliverable_idx ON chat_staged_files (chat_id) WHERE state IN ('pending', 'delivering');

CREATE TABLE chat_staged_file_chunks (
    staged_file_id uuid NOT NULL REFERENCES chat_staged_files(id) ON DELETE CASCADE,
    seq integer NOT NULL CHECK (seq >= 0),
    data bytea NOT NULL,
    PRIMARY KEY (staged_file_id, seq)
);

COMMENT ON TABLE chat_staged_file_chunks IS 'The bytes of a staged chat attachment, in upload order.';
