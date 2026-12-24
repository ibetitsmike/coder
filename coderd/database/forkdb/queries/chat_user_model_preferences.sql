-- Lists the model preferences of a user in one organization. It does not
-- check that the user may still use each model; the caller filters by the
-- models that the user can read.
-- name: GetChatUserModelPreferences :many
SELECT *
FROM chat_user_model_preferences
WHERE organization_id = @organization_id
    AND user_id = @user_id
ORDER BY model_config_id;

-- The model must belong to the organization, or the foreign key rejects the
-- row.
-- name: UpsertChatUserModelPreference :one
INSERT INTO chat_user_model_preferences (
    organization_id,
    user_id,
    model_config_id,
    preference,
    updated_at
) VALUES (
    @organization_id,
    @user_id,
    @model_config_id,
    @preference,
    @updated_at
)
ON CONFLICT (organization_id, user_id, model_config_id) DO UPDATE SET
    preference = EXCLUDED.preference,
    updated_at = EXCLUDED.updated_at
RETURNING *;

-- Restores a model to the default display. Deleting a missing row deletes
-- nothing.
-- name: DeleteChatUserModelPreference :exec
DELETE FROM chat_user_model_preferences
WHERE organization_id = @organization_id
    AND user_id = @user_id
    AND model_config_id = @model_config_id;
