-- name: GetSystemSettings :one
SELECT id, device_id, device_id_auto, updated_at
FROM system_settings
WHERE id = 1
LIMIT 1;

-- name: UpsertSystemSettings :exec
INSERT INTO system_settings (id, device_id, device_id_auto, updated_at)
VALUES (1, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
    device_id = excluded.device_id,
    device_id_auto = excluded.device_id_auto,
    updated_at = excluded.updated_at;
