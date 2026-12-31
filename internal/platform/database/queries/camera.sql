-- name: CountCameras :one
SELECT COUNT(*) FROM cameras;

-- name: CountCamerasByID :one
SELECT COUNT(*) FROM cameras
WHERE id = ?;

-- name: CreateCamera :exec
INSERT INTO cameras (id, name, enabled, revision, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?);

-- name: CreateCameraStream :one
INSERT INTO camera_streams (
    camera_id, role, protocol, encrypted_uri, transport, codec,
    width, height, fps_numerator, fps_denominator, created_at, updated_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: GetCameraByID :one
SELECT id, name, enabled, revision, created_at, updated_at
FROM cameras
WHERE id = ?
LIMIT 1;

-- name: ListCameras :many
SELECT id, name, enabled, revision, created_at, updated_at
FROM cameras
ORDER BY created_at DESC, id ASC
LIMIT ? OFFSET ?;

-- name: ListCameraStreamsByCameraID :many
SELECT
    id, camera_id, role, protocol, encrypted_uri, transport, codec,
    width, height, fps_numerator, fps_denominator, created_at, updated_at
FROM camera_streams
WHERE camera_id = ?
ORDER BY id ASC;

-- name: ListCameraStreamsByCameraIDs :many
SELECT
    id, camera_id, role, protocol, encrypted_uri, transport, codec,
    width, height, fps_numerator, fps_denominator, created_at, updated_at
FROM camera_streams
WHERE camera_id IN (sqlc.slice('camera_ids'))
ORDER BY camera_id ASC, id ASC;

-- name: UpdateCameraWithRevision :execrows
UPDATE cameras
SET name = ?,
    enabled = ?,
    revision = ?,
    updated_at = ?
WHERE id = ? AND revision = ?;

-- name: DeleteCameraStreamsByCameraID :exec
DELETE FROM camera_streams
WHERE camera_id = ?;

-- name: DeleteCameraByID :exec
DELETE FROM cameras
WHERE id = ?;

-- name: CountEncryptedCameraStreams :one
SELECT COUNT(*) FROM camera_streams
WHERE encrypted_uri IS NOT NULL AND length(encrypted_uri) > 0;

-- name: FindExistingCameraIDs :many
SELECT id FROM cameras
WHERE id IN (sqlc.slice('camera_ids'));
