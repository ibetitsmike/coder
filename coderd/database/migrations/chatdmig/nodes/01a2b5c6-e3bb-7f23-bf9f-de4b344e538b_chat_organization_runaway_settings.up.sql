-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema

CREATE TABLE chat_organization_runaway_settings (
    organization_id uuid PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    -- The API does not accept pause yet.
    mode text CHECK (mode IN ('off', 'observe', 'pause')),
    same_result_hint integer CHECK (same_result_hint BETWEEN 2 AND 199),
    same_result_pause integer CHECK (same_result_pause BETWEEN 3 AND 200),
    same_failure_hint integer CHECK (same_failure_hint BETWEEN 2 AND 199),
    same_failure_pause integer CHECK (same_failure_pause BETWEEN 3 AND 200),
    same_failure_slow_hint integer CHECK (same_failure_slow_hint BETWEEN 2 AND 199),
    same_failure_slow_pause integer CHECK (same_failure_slow_pause BETWEEN 3 AND 200),
    no_new_command_hint integer CHECK (no_new_command_hint BETWEEN 2 AND 199),
    no_new_command_pause integer CHECK (no_new_command_pause BETWEEN 3 AND 200),
    max_chats_per_root_chat integer CHECK (max_chats_per_root_chat BETWEEN 1 AND 10000),
    max_chats_per_user integer CHECK (max_chats_per_user BETWEEN 1 AND 10000),
    max_workspaces_per_root_chat integer CHECK (max_workspaces_per_root_chat BETWEEN 1 AND 10000),
    max_workspaces_per_user integer CHECK (max_workspaces_per_user BETWEEN 1 AND 10000),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK (same_result_hint < same_result_pause),
    CHECK (same_failure_hint < same_failure_pause),
    CHECK (same_failure_slow_hint < same_failure_slow_pause),
    CHECK (no_new_command_hint < no_new_command_pause)
);

COMMENT ON TABLE chat_organization_runaway_settings IS 'Settings of the fork-runaway-guard experiment for an organization. A NULL column uses the default.';
