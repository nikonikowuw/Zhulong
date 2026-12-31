-- name: ListCanvasMaps :many
SELECT id, name, image_path, width, height, created_at, updated_at, storage_backend
FROM canvas_maps
ORDER BY created_at ASC, id ASC;

-- name: GetCanvasMapByID :one
SELECT id, name, image_path, width, height, created_at, updated_at, storage_backend
FROM canvas_maps
WHERE id = ?
LIMIT 1;

-- name: CreateCanvasMap :exec
INSERT INTO canvas_maps (id, name, image_path, width, height, created_at, updated_at, storage_backend)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: UpdateCanvasMapName :exec
UPDATE canvas_maps
SET name = ?, updated_at = ?
WHERE id = ?;

-- name: DeleteCanvasMap :exec
DELETE FROM canvas_maps
WHERE id = ?;

-- name: ListCameraPositionsByMap :many
SELECT
    p.camera_id,
    CAST(COALESCE(c.name, '') AS TEXT) AS camera_name,
    p.x,
    p.y,
    p.angle
FROM camera_canvas_positions AS p
LEFT JOIN cameras AS c ON c.id = p.camera_id
WHERE p.map_id = ?
ORDER BY COALESCE(c.name, '') ASC, p.camera_id ASC;

-- name: DeleteCameraPositionsByMap :exec
DELETE FROM camera_canvas_positions
WHERE map_id = ?;

-- name: CreateCameraPosition :exec
INSERT INTO camera_canvas_positions (camera_id, map_id, x, y, angle, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: ListLocalCanvasMaps :many
SELECT id, image_path
FROM canvas_maps
WHERE storage_backend = 'local'
ORDER BY created_at ASC, id ASC;

-- name: MarkCanvasMapMigrated :exec
UPDATE canvas_maps
SET storage_backend = ?, updated_at = ?
WHERE id = ? AND storage_backend = 'local';
