-- name: CreateTask :exec
INSERT INTO analysis_tasks (id, camera_id, enabled, name, crop_json, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: CreateTaskAlgorithm :exec
INSERT INTO task_algorithms (
    id, task_id, algorithm_id, enabled, sample_fps,
    config_json, region_config_json, created_at, updated_at, schedule_json, clip_config_json
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: UpdateTask :exec
UPDATE analysis_tasks
SET camera_id = ?,
    enabled = ?,
    name = ?,
    crop_json = ?,
    updated_at = ?
WHERE id = ?;

-- name: UpdateTaskAlgorithm :exec
UPDATE task_algorithms
SET enabled = ?,
    sample_fps = ?,
    config_json = ?,
    region_config_json = ?,
    schedule_json = ?,
    clip_config_json = ?,
    updated_at = ?
WHERE id = ?;

-- name: GetTaskByID :one
SELECT id, camera_id, enabled, name, crop_json, created_at, updated_at
FROM analysis_tasks
WHERE id = ?
LIMIT 1;

-- name: GetTaskByCameraID :one
SELECT id, camera_id, enabled, name, crop_json, created_at, updated_at
FROM analysis_tasks
WHERE camera_id = ?
LIMIT 1;

-- name: ListTasks :many
SELECT id, camera_id, enabled, name, crop_json, created_at, updated_at
FROM analysis_tasks
ORDER BY created_at ASC;

-- name: ListTasksByCameraID :many
SELECT id, camera_id, enabled, name, crop_json, created_at, updated_at
FROM analysis_tasks
WHERE camera_id = ?
ORDER BY created_at ASC;

-- name: ListTasksByAlgorithmID :many
SELECT DISTINCT
    analysis_tasks.id,
    analysis_tasks.camera_id,
    analysis_tasks.enabled,
    analysis_tasks.name,
    analysis_tasks.crop_json,
    analysis_tasks.created_at,
    analysis_tasks.updated_at
FROM analysis_tasks
JOIN task_algorithms ON task_algorithms.task_id = analysis_tasks.id
WHERE task_algorithms.algorithm_id = ?
ORDER BY analysis_tasks.created_at ASC;

-- name: ListTaskAlgorithmsByTaskID :many
SELECT
    id, task_id, algorithm_id, enabled, sample_fps,
    config_json, region_config_json, created_at, updated_at, schedule_json, clip_config_json
FROM task_algorithms
WHERE task_id = ?
ORDER BY created_at ASC, id ASC;

-- name: ListTaskAlgorithmsByTaskIDs :many
SELECT
    id, task_id, algorithm_id, enabled, sample_fps,
    config_json, region_config_json, created_at, updated_at, schedule_json, clip_config_json
FROM task_algorithms
WHERE task_id IN (sqlc.slice('task_ids'))
ORDER BY task_id ASC, created_at ASC, id ASC;

-- name: DeleteTaskByID :execrows
DELETE FROM analysis_tasks
WHERE id = ?;

-- name: DeleteTaskAlgorithmsByTaskID :exec
DELETE FROM task_algorithms
WHERE task_id = ?;

-- name: DeleteTaskAlgorithmsExcluding :exec
DELETE FROM task_algorithms
WHERE task_id = ? AND algorithm_id NOT IN (sqlc.slice('keep_ids'));

-- name: CountTasksByCameraID :one
SELECT COUNT(*) FROM analysis_tasks
WHERE camera_id = ?;

-- name: CountEnabledTasksWithActiveAlgorithm :one
SELECT COUNT(*) FROM analysis_tasks
WHERE enabled = 1 AND EXISTS (
    SELECT 1 FROM task_algorithms
    WHERE task_algorithms.task_id = analysis_tasks.id AND task_algorithms.enabled = 1
);

-- name: GetAlgorithmComputeCost :one
SELECT id, compute_cost
FROM algorithms
WHERE id = ?
LIMIT 1;

-- name: ListActiveAlgorithmAllocations :many
SELECT
    task_algorithms.id AS sub_id,
    task_algorithms.sample_fps,
    algorithms.compute_cost,
    task_algorithms.schedule_json
FROM task_algorithms
JOIN analysis_tasks ON analysis_tasks.id = task_algorithms.task_id
JOIN algorithms ON algorithms.id = task_algorithms.algorithm_id
WHERE analysis_tasks.enabled = 1 AND task_algorithms.enabled = 1;

-- name: ListActiveAlgorithmAllocationsExcluding :many
SELECT
    task_algorithms.id AS sub_id,
    task_algorithms.sample_fps,
    algorithms.compute_cost,
    task_algorithms.schedule_json
FROM task_algorithms
JOIN analysis_tasks ON analysis_tasks.id = task_algorithms.task_id
JOIN algorithms ON algorithms.id = task_algorithms.algorithm_id
WHERE analysis_tasks.enabled = 1
  AND task_algorithms.enabled = 1
  AND analysis_tasks.id != ?;
