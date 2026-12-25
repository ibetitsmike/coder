-- name: GetComputeCatalog :one
SELECT * FROM compute_catalogs WHERE organization_id = @organization_id::uuid;

-- name: GetComputeCatalogRevision :one
SELECT revision FROM compute_catalogs WHERE organization_id = @organization_id::uuid;

-- name: CompareAndSwapComputeCatalog :one
WITH inserted AS (
    INSERT INTO compute_catalogs (organization_id, revision, catalog)
    SELECT @organization_id::uuid, 1, @catalog::jsonb
    WHERE @revision::bigint = 0
    ON CONFLICT (organization_id) DO NOTHING
    RETURNING revision
), updated AS (
    UPDATE compute_catalogs AS c
    SET revision = c.revision + 1, catalog = @catalog::jsonb
    WHERE c.organization_id = @organization_id::uuid AND c.revision = @revision::bigint
    RETURNING c.revision
)
SELECT revision FROM (
    SELECT revision FROM inserted
    UNION ALL
    SELECT revision FROM updated
) AS changes;
