-- name: CreateAsyncJob :exec
INSERT INTO system_async_jobs (
    id, type, status, progress, total, processed, succeeded, failed,
    current_stage, current_file, metadata_json, result_json, error_message,
    created_at, updated_at, finished_at, error_code
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetAsyncJobByID :one
SELECT
    id, type, status, progress, total, processed, succeeded, failed,
    current_stage, current_file, metadata_json, result_json, error_message,
    created_at, updated_at, finished_at, error_code
FROM system_async_jobs
WHERE id = ?
LIMIT 1;

-- name: GetAsyncJobStatusByID :one
SELECT id, status
FROM system_async_jobs
WHERE id = ?
LIMIT 1;

-- name: CountAllAsyncJobs :one
SELECT COUNT(*) FROM system_async_jobs;

-- name: CountAsyncJobsByType :one
SELECT COUNT(*) FROM system_async_jobs
WHERE type = ?;

-- name: ListAllAsyncJobs :many
SELECT
    id, type, status, progress, total, processed, succeeded, failed,
    current_stage, current_file, metadata_json, result_json, error_message,
    created_at, updated_at, finished_at, error_code
FROM system_async_jobs
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: ListAsyncJobsByType :many
SELECT
    id, type, status, progress, total, processed, succeeded, failed,
    current_stage, current_file, metadata_json, result_json, error_message,
    created_at, updated_at, finished_at, error_code
FROM system_async_jobs
WHERE type = ?
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: ClaimAsyncJob :execrows
UPDATE system_async_jobs
SET status = 'PROCESSING',
    current_stage = ?,
    current_file = '',
    updated_at = ?
WHERE id = ? AND status = 'PENDING';

-- name: UpdateAsyncJobProgress :exec
UPDATE system_async_jobs
SET status = ?,
    progress = ?,
    total = ?,
    processed = ?,
    succeeded = ?,
    failed = ?,
    current_stage = ?,
    current_file = ?,
    updated_at = ?
WHERE id = ? AND status IN ('PENDING', 'EXTRACTING', 'PROCESSING');

-- name: FinishAsyncJobKeepResult :execrows
UPDATE system_async_jobs
SET status = ?,
    progress = CASE WHEN ? THEN 100 ELSE progress END,
    current_file = '',
    error_code = ?,
    error_message = '',
    updated_at = ?,
    finished_at = ?
WHERE id = ? AND status IN ('PENDING', 'EXTRACTING', 'PROCESSING');

-- name: FinishAsyncJobWithResult :execrows
UPDATE system_async_jobs
SET status = ?,
    progress = CASE WHEN ? THEN 100 ELSE progress END,
    current_file = '',
    error_code = ?,
    error_message = '',
    result_json = ?,
    updated_at = ?,
    finished_at = ?
WHERE id = ? AND status IN ('PENDING', 'EXTRACTING', 'PROCESSING');

-- name: CancelAsyncJob :execrows
UPDATE system_async_jobs
SET status = 'CANCELLED',
    current_file = '',
    current_stage = '',
    updated_at = ?,
    finished_at = ?
WHERE id = ? AND status IN ('PENDING', 'EXTRACTING', 'PROCESSING');

-- name: AbandonAsyncJob :execrows
UPDATE system_async_jobs
SET status = 'FAILED',
    error_code = ?,
    error_message = '',
    current_file = '',
    current_stage = '',
    updated_at = ?,
    finished_at = ?
WHERE id = ? AND status IN ('PENDING', 'EXTRACTING', 'PROCESSING');

-- name: RecoverOrphanAsyncJobs :execrows
UPDATE system_async_jobs
SET status = 'FAILED',
    error_code = ?,
    error_message = '',
    current_file = '',
    current_stage = '',
    updated_at = ?,
    finished_at = ?
WHERE status IN ('PENDING', 'EXTRACTING', 'PROCESSING');
