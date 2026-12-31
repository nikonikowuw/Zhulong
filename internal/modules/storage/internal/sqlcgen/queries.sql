-- name: GetSystemMetadata :one
SELECT key, value, created_at, updated_at
FROM system_metadata
WHERE key = ?
LIMIT 1;

-- name: UpsertSystemMetadata :exec
INSERT INTO system_metadata (key, value, created_at, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(key) DO UPDATE SET
    value = excluded.value,
    updated_at = excluded.updated_at;
