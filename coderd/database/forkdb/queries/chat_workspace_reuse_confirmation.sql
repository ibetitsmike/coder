-- name: GetChatOrganizationWorkspaceReusePolicy :one
SELECT * FROM chat_organization_workspace_reuse_policies WHERE organization_id = @organization_id::uuid;

-- name: UpsertChatOrganizationWorkspaceReusePolicy :one
INSERT INTO chat_organization_workspace_reuse_policies (organization_id, require_confirmation)
VALUES (@organization_id, @require_confirmation)
ON CONFLICT (organization_id) DO UPDATE SET
    require_confirmation = EXCLUDED.require_confirmation,
    updated_at = now()
RETURNING *;

-- name: GetChatMemberWorkspaceReusePreference :one
SELECT * FROM chat_member_workspace_reuse_preferences
WHERE organization_id = @organization_id::uuid AND user_id = @user_id::uuid;

-- name: UpsertChatMemberWorkspaceReusePreference :one
INSERT INTO chat_member_workspace_reuse_preferences (organization_id, user_id, skip_confirmation)
VALUES (@organization_id, @user_id, @skip_confirmation)
ON CONFLICT (organization_id, user_id) DO UPDATE SET
    skip_confirmation = EXCLUDED.skip_confirmation,
    updated_at = now()
RETURNING *;
