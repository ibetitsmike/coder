-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema
-- requires: 01a27e6f-89a0-7091-803e-d393fa5f8bfd_chat_user_notification_tool_calls

-- A chat that wants to attach an existing workspace asks its owner first.
-- An organization admin can make that confirmation mandatory. Otherwise a
-- member may opt out for themselves. With neither row, confirmation is on.
CREATE TABLE chat_organization_workspace_reuse_policies (
    organization_id uuid PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    require_confirmation boolean NOT NULL DEFAULT false,
    updated_at timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE chat_organization_workspace_reuse_policies IS 'Workspace reuse policy of an organization. require_confirmation makes the owner confirm every attachment, whatever members prefer.';

CREATE TABLE chat_member_workspace_reuse_preferences (
    organization_id uuid NOT NULL,
    user_id uuid NOT NULL,
    skip_confirmation boolean NOT NULL DEFAULT false,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (organization_id, user_id),
    FOREIGN KEY (organization_id, user_id) REFERENCES organization_members(organization_id, user_id) ON DELETE CASCADE
);

COMMENT ON TABLE chat_member_workspace_reuse_preferences IS 'Workspace reuse preference of an organization member. skip_confirmation applies only while the organization does not require confirmation.';
