-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema

-- One row per model that a user favorited or hid in the model picker, in the
-- fork-model-preferences experiment. A model config belongs to one
-- organization, so the preferences of a user are per organization through the
-- model. A model without a row shows as usual, so restoring a model deletes
-- its row. The preference changes only what the picker shows, never which
-- model a chat uses or who may use it.
CREATE TABLE chat_user_model_preferences (
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    model_config_id uuid NOT NULL REFERENCES chat_model_configs(id) ON DELETE CASCADE,
    preference text NOT NULL CHECK (preference IN ('favorite', 'hidden')),
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (user_id, model_config_id)
);
CREATE INDEX chat_user_model_preferences_model_config_id_idx ON chat_user_model_preferences (model_config_id);
