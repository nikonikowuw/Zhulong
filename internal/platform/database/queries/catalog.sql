-- name: CreateAlgorithm :exec
INSERT INTO algorithms (
    id, name, version, task_type, category, target_arch, target_device,
    compute_cost, memory_mb, description, manifest_json, config_schema_json,
    status, previous_version, supports_motion_gate, created_at, updated_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetAlgorithmByID :one
SELECT
    id, name, version, task_type, category, target_arch, target_device,
    compute_cost, memory_mb, description, manifest_json, config_schema_json,
    status, previous_version, created_at, updated_at, supports_motion_gate
FROM algorithms
WHERE id = ?
LIMIT 1;

-- name: GetAlgorithmByName :one
SELECT
    id, name, version, task_type, category, target_arch, target_device,
    compute_cost, memory_mb, description, manifest_json, config_schema_json,
    status, previous_version, created_at, updated_at, supports_motion_gate
FROM algorithms
WHERE name = ?
LIMIT 1;

-- name: ListAlgorithms :many
SELECT
    id, name, version, task_type, category, target_arch, target_device,
    compute_cost, memory_mb, description, manifest_json, config_schema_json,
    status, previous_version, created_at, updated_at, supports_motion_gate
FROM algorithms
ORDER BY created_at ASC;

-- name: UpdateAlgorithm :exec
UPDATE algorithms
SET name = ?,
    version = ?,
    task_type = ?,
    category = ?,
    target_arch = ?,
    target_device = ?,
    compute_cost = ?,
    memory_mb = ?,
    description = ?,
    manifest_json = ?,
    config_schema_json = ?,
    status = ?,
    previous_version = ?,
    supports_motion_gate = ?,
    created_at = ?,
    updated_at = ?
WHERE id = ?;

-- name: UpdateAlgorithmStatus :execrows
UPDATE algorithms
SET status = ?, updated_at = ?
WHERE id = ?;

-- name: RollbackAlgorithmVersion :execrows
UPDATE algorithms
SET version = ?, previous_version = ?, status = ?, updated_at = ?
WHERE id = ?;

-- name: DeleteAlgorithm :execrows
DELETE FROM algorithms
WHERE id = ?;

-- name: FindAlgorithmSnapshotsByIDs :many
SELECT id, name, version
FROM algorithms
WHERE id IN (sqlc.slice('ids'));

-- name: ListCameraIDsByAlgorithm :many
SELECT DISTINCT analysis_tasks.camera_id
FROM task_algorithms
JOIN analysis_tasks ON analysis_tasks.id = task_algorithms.task_id
WHERE task_algorithms.algorithm_id = ?
ORDER BY analysis_tasks.camera_id;

-- name: CountRecognitionsByAlgorithm :one
SELECT COUNT(*) FROM recognitions
WHERE algorithm_id = ?;

-- name: CountAlarmsByAlgorithm :one
SELECT COUNT(*) FROM alarms
WHERE algorithm_id = ?;

-- name: CountCapturesByAlgorithm :one
SELECT COUNT(*) FROM captures
WHERE algorithm_id = ?;
