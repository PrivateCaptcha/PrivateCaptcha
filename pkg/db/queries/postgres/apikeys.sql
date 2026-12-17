-- name: GetAPIKeyByExternalID :one
SELECT * FROM backend.apikeys WHERE external_id = $1;

-- name: GetUserAPIKeys :many
WITH user_keys AS (
    SELECT id, expires_at FROM backend.apikeys
    WHERE user_id = sqlc.arg(user_id)::int
      AND ((enabled IS TRUE AND expires_at > sqlc.arg(as_of)::timestamptz)
        OR (sqlc.arg(expired_limit)::int > 0 AND expires_at <= sqlc.arg(as_of)::timestamptz))
), selected_keys AS (
    SELECT id FROM user_keys WHERE expires_at > sqlc.arg(as_of)::timestamptz
    UNION ALL
    (
        SELECT id FROM user_keys WHERE expires_at <= sqlc.arg(as_of)::timestamptz
        ORDER BY expires_at DESC, id DESC
        LIMIT sqlc.arg(expired_limit)::int
    )
)
SELECT apikeys.*
FROM selected_keys JOIN backend.apikeys USING (id)
ORDER BY apikeys.expires_at DESC, apikeys.id DESC;

-- name: GetUserAPIKeyByName :one
SELECT * FROM backend.apikeys WHERE user_id = $1 AND name = $2 AND enabled IS TRUE AND expires_at > NOW();

-- name: CreateAPIKey :one
INSERT INTO backend.apikeys (name, user_id, expires_at, requests_per_second, requests_burst, period, scope, readonly, org_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING *;

-- name: UpdateAPIKey :one
UPDATE backend.apikeys SET expires_at = $1, enabled = $2, updated_at = NOW() WHERE external_id = $3 RETURNING *;

-- name: RotateAPIKey :one
UPDATE backend.apikeys SET external_id = gen_random_uuid(), expires_at = NOW() + period, updated_at = NOW() WHERE id = $1 AND user_id = $2 RETURNING *;

-- name: DeleteUserAPIKeys :many
DELETE FROM backend.apikeys WHERE user_id = $1 RETURNING external_id;

-- name: DeleteAPIKey :one
DELETE FROM backend.apikeys WHERE id=$1 AND user_id = $2 RETURNING *;

-- name: DeleteExpiredAPIKeys :many
DELETE FROM backend.apikeys WHERE expires_at < $1 RETURNING external_id;

-- name: UpdateAPIKeysLastUsedAt :execrows
UPDATE backend.apikeys SET last_used_at = NOW() WHERE id = ANY($1::int[]);
