-- name: CountActiveAPITokens :one
SELECT COUNT(*) FROM api_tokens
WHERE revoked_at IS NULL;

-- name: CreateAPIToken :exec
INSERT INTO api_tokens (id, name, token_hash, masked_key, created_at, last_used_at, revoked_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: ListActiveAPITokens :many
SELECT id, name, token_hash, masked_key, created_at, last_used_at, revoked_at
FROM api_tokens
WHERE revoked_at IS NULL
ORDER BY created_at DESC;

-- name: ListAllAPITokens :many
SELECT id, name, token_hash, masked_key, created_at, last_used_at, revoked_at
FROM api_tokens
ORDER BY created_at DESC;

-- name: GetActiveAPITokenByHash :one
SELECT id, name, token_hash, masked_key, created_at, last_used_at, revoked_at
FROM api_tokens
WHERE token_hash = ? AND revoked_at IS NULL
LIMIT 1;

-- name: GetAPITokenByID :one
SELECT id, name, token_hash, masked_key, created_at, last_used_at, revoked_at
FROM api_tokens
WHERE id = ?
LIMIT 1;

-- name: RevokeAPIToken :exec
UPDATE api_tokens
SET revoked_at = ?
WHERE id = ? AND revoked_at IS NULL;

-- name: TouchAPITokenLastUsed :exec
UPDATE api_tokens
SET last_used_at = ?
WHERE id = ?;
