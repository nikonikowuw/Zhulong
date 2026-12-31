-- name: CreateEventClip :exec
INSERT INTO event_clips (
    id, camera_id, path, codec, status, partial, started_at, ended_at,
    duration_ms, size_bytes, created_at, storage_backend, upload_status
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: SetEventClipUploadStatus :exec
UPDATE event_clips
SET storage_backend = ?, upload_status = ?
WHERE id = ?;

-- name: ListPendingUploadClips :many
SELECT
    id, camera_id, path, codec, status, partial, started_at, ended_at,
    duration_ms, size_bytes, created_at, storage_backend, upload_status
FROM event_clips
WHERE storage_backend <> 'local'
  AND status IN ('completed', 'truncated')
  AND upload_status IN ('pending', 'failed')
ORDER BY started_at ASC, id ASC
LIMIT ?;

-- name: GetEventClipByID :one
SELECT
    id, camera_id, path, codec, status, partial, started_at, ended_at,
    duration_ms, size_bytes, created_at, storage_backend, upload_status
FROM event_clips
WHERE id = ?
LIMIT 1;

-- name: GetEventClipsByIDs :many
SELECT id, path, codec, status, partial, duration_ms, storage_backend, upload_status
FROM event_clips
WHERE id IN (sqlc.slice('ids'));

-- name: SumUploadedClipBytes :one
SELECT CAST(COALESCE(SUM(size_bytes), 0) AS INTEGER) AS total_bytes
FROM event_clips
WHERE storage_backend = ? AND upload_status = ?;

-- name: ListLocalFinishedClips :many
SELECT id, path
FROM event_clips
WHERE storage_backend = 'local' AND status IN ('completed', 'truncated')
ORDER BY created_at ASC, id ASC;

-- name: MarkEventClipMigrated :exec
UPDATE event_clips
SET storage_backend = ?, upload_status = ?
WHERE id = ? AND storage_backend = 'local';

-- name: FinishEventClip :execrows
UPDATE event_clips
SET status = ?,
    partial = ?,
    duration_ms = ?,
    size_bytes = ?,
    ended_at = ?,
    codec = CASE WHEN ? != '' THEN ? ELSE codec END
WHERE id = ? AND status = 'recording';

-- name: ListRecordingEventClips :many
SELECT
    id, camera_id, path, codec, status, partial, started_at, ended_at,
    duration_ms, size_bytes, created_at, storage_backend, upload_status
FROM event_clips
WHERE status = 'recording'
ORDER BY id;

-- name: ListFinishedEventClipsAfter :many
SELECT
    id, camera_id, path, codec, status, partial, started_at, ended_at,
    duration_ms, size_bytes, created_at, storage_backend, upload_status
FROM event_clips
WHERE id > ? AND status IN ('completed', 'truncated')
ORDER BY id
LIMIT ?;

-- name: DeleteNonRecordingEventClips :execrows
DELETE FROM event_clips
WHERE id IN (sqlc.slice('ids')) AND status <> 'recording';

-- name: DeleteFailedEventClipsBefore :execrows
DELETE FROM event_clips
WHERE status = 'failed' AND started_at < ?;
