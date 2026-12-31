-- name: GetSystemTimeConfig :one
SELECT id, mode, ntp_servers, sync_interval_seconds, timezone, updated_at
FROM system_time_configs
WHERE id = 1
LIMIT 1;

-- name: UpsertSystemTimeConfig :exec
INSERT INTO system_time_configs (id, mode, ntp_servers, sync_interval_seconds, timezone, updated_at)
VALUES (1, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
    mode = excluded.mode,
    ntp_servers = excluded.ntp_servers,
    sync_interval_seconds = excluded.sync_interval_seconds,
    timezone = excluded.timezone,
    updated_at = excluded.updated_at;
