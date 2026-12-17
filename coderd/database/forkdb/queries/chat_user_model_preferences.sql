-- Lists the model preferences of a user in one organization. It does not
-- check that the user may still use each model; the caller filters by the
-- models that the user can read.
-- name: GetChatUserModelPreferences :many
SELECT p.*
FROM chat_user_model_preferences p
JOIN chat_model_configs c ON c.id = p.model_config_id
WHERE p.user_id = @user_id
    AND c.organization_id = @organization_id
ORDER BY p.model_config_id;

-- name: UpsertChatUserModelPreference :one
INSERT INTO chat_user_model_preferences (
    user_id,
    model_config_id,
    preference,
    updated_at
) VALUES (
    @user_id,
    @model_config_id,
    @preference,
    @updated_at
)
ON CONFLICT (user_id, model_config_id) DO UPDATE SET
    preference = EXCLUDED.preference,
    updated_at = EXCLUDED.updated_at
RETURNING *;

-- Restores a model to the default display. Deleting a missing row deletes
-- nothing.
-- name: DeleteChatUserModelPreference :exec
DELETE FROM chat_user_model_preferences
WHERE user_id = @user_id
    AND model_config_id = @model_config_id;
