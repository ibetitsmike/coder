-- name: GetChatOrganizationRunawaySettings :one
SELECT * FROM chat_organization_runaway_settings WHERE organization_id = @organization_id::uuid;

-- name: UpsertChatOrganizationRunawaySettings :one
-- Replaces the row. A NULL column uses the default.
INSERT INTO chat_organization_runaway_settings (
    organization_id,
    mode,
    same_result_hint,
    same_result_pause,
    same_failure_hint,
    same_failure_pause,
    same_failure_slow_hint,
    same_failure_slow_pause,
    no_new_command_hint,
    no_new_command_pause,
    max_chats_per_root_chat,
    max_chats_per_user,
    max_workspaces_per_root_chat,
    max_workspaces_per_user
)
VALUES (
    @organization_id,
    sqlc.narg('mode')::text,
    sqlc.narg('same_result_hint')::integer,
    sqlc.narg('same_result_pause')::integer,
    sqlc.narg('same_failure_hint')::integer,
    sqlc.narg('same_failure_pause')::integer,
    sqlc.narg('same_failure_slow_hint')::integer,
    sqlc.narg('same_failure_slow_pause')::integer,
    sqlc.narg('no_new_command_hint')::integer,
    sqlc.narg('no_new_command_pause')::integer,
    sqlc.narg('max_chats_per_root_chat')::integer,
    sqlc.narg('max_chats_per_user')::integer,
    sqlc.narg('max_workspaces_per_root_chat')::integer,
    sqlc.narg('max_workspaces_per_user')::integer
)
ON CONFLICT (organization_id) DO UPDATE SET
    mode = EXCLUDED.mode,
    same_result_hint = EXCLUDED.same_result_hint,
    same_result_pause = EXCLUDED.same_result_pause,
    same_failure_hint = EXCLUDED.same_failure_hint,
    same_failure_pause = EXCLUDED.same_failure_pause,
    same_failure_slow_hint = EXCLUDED.same_failure_slow_hint,
    same_failure_slow_pause = EXCLUDED.same_failure_slow_pause,
    no_new_command_hint = EXCLUDED.no_new_command_hint,
    no_new_command_pause = EXCLUDED.no_new_command_pause,
    max_chats_per_root_chat = EXCLUDED.max_chats_per_root_chat,
    max_chats_per_user = EXCLUDED.max_chats_per_user,
    max_workspaces_per_root_chat = EXCLUDED.max_workspaces_per_root_chat,
    max_workspaces_per_user = EXCLUDED.max_workspaces_per_user,
    updated_at = now()
RETURNING *;
