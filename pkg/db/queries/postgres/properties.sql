-- name: GetPropertiesByExternalID :many
SELECT * from backend.properties WHERE external_id = ANY($1::UUID[]);

-- name: GetPropertiesByID :many
SELECT * from backend.properties WHERE id = ANY($1::INT[]);

-- name: GetPropertyByExternalID :one
SELECT * from backend.properties WHERE external_id = $1;

-- name: GetPropertyDomainsToNormalize :one
WITH batch AS (
    SELECT id, domain, (domain COLLATE "C" ~ '^[a-z0-9.-]*$' AND domain NOT LIKE '%.') AS ordinary
    FROM backend.properties src
    WHERE src.id > sqlc.arg(after_id) AND src.domain_ascii IS NULL
    ORDER BY src.id LIMIT sqlc.arg(batch_size)
), marked AS (
    UPDATE backend.properties p SET domain_ascii = ''
    FROM batch b WHERE p.id = b.id AND b.ordinary AND p.domain_ascii IS NULL
)
SELECT COALESCE(MAX(id), 0)::int AS last_id, COUNT(*) AS batch_count,
       (ARRAY_AGG(id ORDER BY id) FILTER (WHERE NOT ordinary))::int[] AS ids,
       (ARRAY_AGG(domain ORDER BY id) FILTER (WHERE NOT ordinary))::text[] AS domains
FROM batch;

-- name: BackfillPropertyDomains :exec
WITH domains AS (
    SELECT UNNEST(sqlc.arg(ids)::int[]) AS id, UNNEST(sqlc.arg(domains)::text[]) AS domain_ascii
)
UPDATE backend.properties p SET domain_ascii = d.domain_ascii
FROM domains d WHERE p.id = d.id AND p.domain_ascii IS NULL;

-- name: CheckPropertyDomainAllowed :one
WITH domain_owners AS (
    SELECT COALESCE(NULLIF(p.domain_ascii, ''), p.domain) AS hostname, p.org_owner_id
    FROM backend.properties p
    JOIN backend.organizations o ON o.id = p.org_id
    JOIN backend.users owner ON owner.id = p.org_owner_id
    JOIN backend.subscriptions s ON s.id = owner.subscription_id
    WHERE (COALESCE(NULLIF(p.domain_ascii, ''), p.domain) = sqlc.arg(hostname)::text
           OR (p.allow_subdomains AND COALESCE(NULLIF(p.domain_ascii, ''), p.domain) = ANY(sqlc.arg(parent_domains)::text[])))
      AND p.deleted_at IS NULL AND o.deleted_at IS NULL
      AND owner.deleted_at IS NULL AND owner.enabled
      AND s.source = 'external' AND s.status = 'active'
), related_owners AS (
    SELECT o.user_id FROM backend.organizations o
    JOIN backend.organization_users ou ON ou.org_id = o.id
    JOIN backend.users creator ON creator.id = sqlc.arg(creator_id)::int
    WHERE o.deleted_at IS NULL
      AND (ou.user_id = creator.id OR (ou.user_id IS NULL AND LOWER(ou.email) = LOWER(creator.email)))
)
SELECT CASE
    WHEN sqlc.arg(reserved_domain)::boolean THEN EXISTS (
        SELECT 1 FROM backend.properties WHERE external_id = sqlc.arg(portal_login_id)::uuid AND org_id = sqlc.arg(org_id)::int
    )
    ELSE NOT EXISTS (
        -- Require a relationship for each protected domain, including matching parents.
        SELECT 1 FROM domain_owners d
        GROUP BY d.hostname
        HAVING BOOL_OR(d.org_owner_id = sqlc.arg(creator_id)::int OR d.org_owner_id IN (SELECT user_id FROM related_owners)) IS NOT TRUE
    )
END::boolean AS allowed;

-- name: CreateProperty :one
INSERT INTO backend.properties (name, org_id, creator_id, org_owner_id, domain, level, growth, validity_interval, allow_subdomains, allow_localhost, max_replay_count, challenge, edge_token_validity_interval, domain_ascii)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, COALESCE(sqlc.narg(challenge)::backend.challenge_type, 'blake2b'::backend.challenge_type), sqlc.arg(edge_token_validity_interval)::interval, sqlc.narg(domain_ascii))
RETURNING *;

-- name: UpdateProperty :one
WITH old AS (
    SELECT * FROM backend.properties p
    WHERE p.id = $1 AND (p.creator_id = $9 OR p.org_owner_id = $9) AND (p.org_id = $10 OR $10 IS NULL) AND p.enabled = TRUE AND p.deleted_at is NULL
    FOR UPDATE
),
upd AS (
    UPDATE backend.properties p
    SET name = CASE WHEN sqlc.arg(preserve_basic_settings)::boolean THEN p.name ELSE $2 END,
        level = CASE WHEN sqlc.arg(preserve_basic_settings)::boolean OR sqlc.arg(preserve_level)::boolean THEN p.level ELSE $3 END,
        growth = CASE WHEN sqlc.arg(preserve_basic_settings)::boolean OR sqlc.arg(preserve_growth)::boolean THEN p.growth ELSE $4 END,
        validity_interval = CASE WHEN sqlc.arg(preserve_basic_settings)::boolean OR sqlc.arg(preserve_validity_interval)::boolean THEN p.validity_interval ELSE $5 END,
        allow_subdomains = CASE WHEN sqlc.arg(preserve_basic_settings)::boolean OR sqlc.arg(preserve_allow_subdomains)::boolean THEN p.allow_subdomains ELSE $6 END,
        allow_localhost = CASE WHEN sqlc.arg(preserve_basic_settings)::boolean OR sqlc.arg(preserve_allow_localhost)::boolean THEN p.allow_localhost ELSE $7 END,
        max_replay_count = CASE WHEN sqlc.arg(preserve_basic_settings)::boolean OR sqlc.arg(preserve_max_replay_count)::boolean THEN p.max_replay_count ELSE $8 END,
        challenge = CASE WHEN sqlc.arg(preserve_basic_settings)::boolean THEN p.challenge ELSE COALESCE(sqlc.narg(challenge)::backend.challenge_type, p.challenge) END,
        edge_token_validity_interval = CASE WHEN sqlc.arg(preserve_edge_token_validity)::boolean
            THEN p.edge_token_validity_interval ELSE sqlc.arg(edge_token_validity_interval)::interval END,
        updated_at = NOW()
    WHERE p.id = (SELECT id FROM old)
      AND sqlc.arg(edge_token_validity_interval)::interval BETWEEN INTERVAL '0 seconds' AND INTERVAL '24 hours'
      AND (p.domain <> '' OR sqlc.arg(edge_token_validity_interval)::interval = INTERVAL '0 seconds')
    RETURNING * -- This ensures the final SELECT only returns data if the update actually happened
)
SELECT
    upd.*,
    old.name AS old_name,
    old.level AS old_level,
    old.growth AS old_growth,
    old.validity_interval AS old_validity_interval,
    old.allow_subdomains AS old_allow_subdomains,
    old.allow_localhost AS old_allow_localhost,
    old.max_replay_count AS old_max_replay_count,
    old.challenge AS old_challenge,
    old.edge_token_validity_interval AS old_edge_token_validity_interval
FROM upd
CROSS JOIN old;

-- name: MoveProperty :one
UPDATE backend.properties p SET org_id = $2, org_owner_id = $3, updated_at = NOW()
WHERE p.id = $1 AND (p.creator_id = @user_id OR p.org_owner_id = @user_id)
  AND NOT EXISTS (SELECT 1 FROM backend.forms f WHERE f.property_id = p.id)
RETURNING *;

-- name: MovePropertyWithForm :one
UPDATE backend.properties p SET org_id = $2, org_owner_id = $3, updated_at = NOW()
WHERE p.id = $1 AND (creator_id = @user_id OR org_owner_id = @user_id)
RETURNING *;

-- name: GetOrgPropertyByName :one
SELECT * from backend.properties WHERE org_id = $1 AND name = $2 AND deleted_at IS NULL;

-- name: GetPropertyByID :one
SELECT * from backend.properties WHERE id = $1;

-- name: GetOrgPropertiesByDateAscending :many
SELECT *
FROM backend.properties
WHERE org_id = $1 AND deleted_at IS NULL AND enabled = TRUE
ORDER BY created_at ASC, id ASC
OFFSET $2
LIMIT $3;

-- name: GetOrgPropertiesByDateDescending :many
SELECT *
FROM backend.properties
WHERE org_id = $1 AND deleted_at IS NULL AND enabled = TRUE
ORDER BY created_at DESC, id DESC
OFFSET $2
LIMIT $3;

-- name: GetOrgPropertiesByNameAscending :many
SELECT *
FROM backend.properties
WHERE org_id = $1 AND deleted_at IS NULL AND enabled = TRUE
ORDER BY name ASC, id ASC
OFFSET $2
LIMIT $3;

-- name: GetOrgPropertiesByNameDescending :many
SELECT *
FROM backend.properties
WHERE org_id = $1 AND deleted_at IS NULL AND enabled = TRUE
ORDER BY name DESC, id DESC
OFFSET $2
LIMIT $3;

-- name: SoftDeleteProperty :one
UPDATE backend.properties p SET deleted_at = NOW(), updated_at = NOW(), name = name || ' deleted_' || substr(md5(random()::text), 1, 8)
WHERE p.id = $1
  AND NOT EXISTS (SELECT 1 FROM backend.forms f WHERE f.property_id = p.id AND f.deleted_at IS NULL)
RETURNING *;

-- name: SoftDeletePropertyWithForm :one
UPDATE backend.properties p SET deleted_at = NOW(), updated_at = NOW(), name = name || ' deleted_' || substr(md5(random()::text), 1, 8)
WHERE p.id = $1
RETURNING *;

-- name: SoftDeleteProperties :many
UPDATE backend.properties p SET deleted_at = NOW(), updated_at = NOW(), name = name || ' deleted_' || substr(md5(random()::text), 1, 8)
WHERE p.id = ANY($1::INT[])
  AND (p.creator_id = $2 OR p.org_owner_id = $2)
  AND (p.org_id = $3 OR $3 IS NULL)
  AND deleted_at IS NULL
  AND enabled = TRUE
  AND NOT EXISTS (SELECT 1 FROM backend.forms f WHERE f.property_id = p.id AND f.deleted_at IS NULL)
RETURNING *;

-- name: GetSoftDeletedProperties :many
SELECT sqlc.embed(p)
FROM backend.properties p
JOIN backend.organizations o ON p.org_id = o.id
JOIN backend.users u ON o.user_id = u.id
WHERE p.deleted_at IS NOT NULL
  AND p.deleted_at < $1
  AND o.deleted_at IS NULL
  AND u.deleted_at IS NULL
LIMIT $2;

-- name: DeleteProperties :execrows
DELETE FROM backend.properties WHERE id = ANY($1::INT[]);

-- name: GetProperties :many
SELECT * FROM backend.properties LIMIT $1;

-- name: GetUserPropertiesCount :one
SELECT COUNT(*) as count FROM backend.properties WHERE org_owner_id = $1 AND deleted_at IS NULL;

-- name: GetOrgPropertiesCount :one
SELECT COUNT(*) as count FROM backend.properties WHERE org_id = $1 AND deleted_at IS NULL AND enabled = TRUE;

-- name: TransferOrgProperties :execrows
UPDATE backend.properties SET org_owner_id = $2, updated_at = NOW() WHERE org_id = $1 AND org_owner_id = $3;

-- name: GetPropertyAccessViolations :many
SELECT p.id
FROM backend.properties p
LEFT JOIN backend.organization_users ou ON p.org_id = ou.org_id AND ou.user_id = $2 AND ou.level != 'invited'
WHERE p.id = ANY($1::INT[])
  AND NOT (
    p.org_owner_id = $2 
    OR (p.creator_id = $2 AND ou.user_id IS NOT NULL)
  );
