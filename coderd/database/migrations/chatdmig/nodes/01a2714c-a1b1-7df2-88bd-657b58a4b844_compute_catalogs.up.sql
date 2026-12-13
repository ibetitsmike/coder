-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema

CREATE TABLE compute_catalogs (
    organization_id uuid PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    revision bigint NOT NULL CHECK (revision > 0),
    catalog jsonb NOT NULL CHECK (jsonb_typeof(catalog) = 'object')
);
