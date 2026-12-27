-- Reports whether the user lets chats attach the user's own workspaces without
-- a question. A user without a row did not choose that.
-- name: GetUserChatWorkspaceReuseSkipConfirmation :one
SELECT EXISTS (
    SELECT 1
    FROM user_configs
    WHERE user_id = @user_id
        AND key = 'chat_workspace_reuse_skip_confirmation'
        AND value = 'true'
);

-- name: UpsertUserChatWorkspaceReuseSkipConfirmation :exec
INSERT INTO user_configs (user_id, key, value)
VALUES (@user_id, 'chat_workspace_reuse_skip_confirmation', (@skip_confirmation::boolean)::text)
ON CONFLICT ON CONSTRAINT user_configs_pkey
DO UPDATE SET value = EXCLUDED.value;
