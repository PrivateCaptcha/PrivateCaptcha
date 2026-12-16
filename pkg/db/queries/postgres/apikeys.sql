-- name: GetAPIKeyByExternalID :one
SELECT * FROM backend.apikeys WHERE external_id = $1;

-- name: GetUserAPIKeys :many
SELECT * FROM backend.apikeys WHERE user_id = $1 AND enabled IS TRUE AND expires_at > NOW();

-- name: GetUserInactiveAPIKeys :many
SELECT id, name, scope, readonly, org_id, last_used_at,
       (CASE WHEN enabled IS NOT TRUE THEN updated_at ELSE expires_at END)::timestamptz AS inactive_at,
       (enabled IS NOT TRUE)::boolean AS revoked
FROM backend.apikeys
WHERE user_id = sqlc.arg(user_id)::int AND (enabled IS NOT TRUE OR expires_at <= NOW() OR expires_at IS NULL)
UNION ALL
SELECT (data->>'id')::int, (data->>'name')::varchar, COALESCE(data->>'scope', 'puzzle')::backend.apikey_scope,
       COALESCE((data->>'readonly')::boolean, FALSE), (data->>'org_id')::int, (data->>'last_used_at')::timestamptz,
       deleted_at, TRUE
FROM backend.deleted_records
WHERE table_name = 'apikeys' AND data->>'user_id' = sqlc.arg(user_id)::int::text
ORDER BY inactive_at DESC NULLS LAST, id DESC
LIMIT sqlc.arg(max_keys)::int;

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

-- name: UpdateAPIKeysLastUsedAt :execrows
UPDATE backend.apikeys SET last_used_at = NOW() WHERE id = ANY($1::int[]);
