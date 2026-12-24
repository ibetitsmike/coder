-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema

-- One row per model that a user favorited or hid in the model picker of one
-- organization, in the fork-model-preferences experiment. The model must
-- belong to that organization. A model without a row shows as usual, so
-- restoring a model deletes its row. The preference changes only what the
-- picker shows, never which model a chat uses or who may use it.
CREATE TABLE chat_user_model_preferences (
    organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    model_config_id uuid NOT NULL,
    preference text NOT NULL CHECK (preference IN ('favorite', 'hidden')),
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (organization_id, user_id, model_config_id),
    FOREIGN KEY (organization_id, model_config_id) REFERENCES chat_model_configs(organization_id, id) ON DELETE CASCADE
);
CREATE INDEX chat_user_model_preferences_model_config_idx ON chat_user_model_preferences (organization_id, model_config_id);
