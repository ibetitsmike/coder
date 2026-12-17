-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema
-- requires: 01a28235-d540-7e2c-acc0-9784b02d0567_chat_workspace_reuse_confirmation

CREATE TYPE chat_workspace_attachment_status AS ENUM (
    'pending',
    'attached',
    'denied',
    'refused',
    'superseded'
);

-- One request_workspace_attachment call of a chat. The row pins the
-- workspace the chat asked for by ID, owner and name, so an attachment only
-- binds that exact workspace. workspace_id has no foreign key: a workspace
-- that is gone refuses the request instead of removing it.
-- organization_id is the chat's organization, so every read and answer is
-- scoped to it.
CREATE TABLE chat_workspace_attachment_requests (
    chat_id uuid NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    tool_call_id text NOT NULL,
    workspace_id uuid NOT NULL,
    workspace_owner_id uuid NOT NULL,
    workspace_owner_username text NOT NULL,
    workspace_name text NOT NULL,
    template_name text NOT NULL,
    confirmation_required boolean NOT NULL,
    status chat_workspace_attachment_status NOT NULL,
    -- The newest user message of the chat when the request was made. A
    -- later user message lets the chat move on from a pending request.
    last_user_message_id bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    decided_at timestamptz,
    PRIMARY KEY (chat_id, tool_call_id)
);

-- A chat waits for at most one answer at a time.
CREATE UNIQUE INDEX chat_workspace_attachment_requests_pending_idx
    ON chat_workspace_attachment_requests (chat_id) WHERE status = 'pending';

COMMENT ON TABLE chat_workspace_attachment_requests IS 'Requests of a chat to attach an existing workspace. Only a pending request can be approved or denied.';
