-- name: CreateRecognition :exec
INSERT INTO recognitions (
    id, camera_id, algorithm_id, algorithm_name, algorithm_version,
    pts, track_id, person_id, person_name, matched_face_id, matched,
    similarity, candidates_json, face_image_path, gallery_image_path,
    image_path, box_json, body_box_json, attributes_json,
    captured_at, created_at, person_external_id, feature_vector,
    landmarks_json, clip_id, clip_offset_ms, storage_backend
) VALUES (
    ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?,
    ?, ?, ?, ?,
    ?, ?, ?, ?,
    ?, ?, ?, ?
);

-- name: GetRecognitionByID :one
SELECT id, camera_id, algorithm_id, algorithm_name, algorithm_version,
       pts, track_id, person_id, person_name, matched_face_id, matched,
       similarity, candidates_json, face_image_path, gallery_image_path,
       image_path, box_json, body_box_json, attributes_json,
       captured_at, created_at, person_external_id, feature_vector,
       landmarks_json, clip_id, clip_offset_ms, storage_backend
FROM recognitions
WHERE id = ?;

-- name: CreateAlarm :exec
INSERT INTO alarms (
    id, camera_id, algorithm_id, algorithm_name, algorithm_version,
    alarm_type, score, box_json, image_path, crop_path, extra_json,
    pts, captured_at, created_at, clip_id, clip_offset_ms, storage_backend
) VALUES (
    ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?
);

-- name: GetAlarmByID :one
SELECT id, camera_id, algorithm_id, algorithm_name, algorithm_version,
       alarm_type, score, box_json, image_path, crop_path, extra_json,
       pts, captured_at, created_at, clip_id, clip_offset_ms, storage_backend
FROM alarms
WHERE id = ?;

-- name: CreateCapture :exec
INSERT INTO captures (
    id, camera_id, target_type, track_id, score, box_json, crop_path,
    image_path, attributes_json, pts, captured_at, created_at,
    algorithm_id, algorithm_name, algorithm_version, landmarks_json, storage_backend
) VALUES (
    ?, ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?
);

-- name: GetCaptureByID :one
SELECT id, camera_id, target_type, track_id, score, box_json, crop_path,
       image_path, attributes_json, pts, captured_at, created_at,
       algorithm_id, algorithm_name, algorithm_version, landmarks_json, storage_backend
FROM captures
WHERE id = ?;

-- name: ListDistinctAlarmTypes :many
SELECT DISTINCT alarm_type
FROM alarms
WHERE alarm_type != ''
ORDER BY alarm_type ASC;

-- name: ListDistinctTargetTypes :many
SELECT DISTINCT target_type
FROM captures
WHERE target_type != ''
ORDER BY target_type ASC;

-- name: BackfillRecognitionPersonExternalID :execrows
UPDATE recognitions
SET person_external_id = ?
WHERE person_id = ? AND person_external_id = '';

-- name: ClearCaptureSnapshotPaths :exec
UPDATE captures SET image_path = '', crop_path = '' WHERE id = ?;

-- name: ClearAlarmSnapshotPaths :exec
UPDATE alarms SET image_path = '', crop_path = '' WHERE id = ?;

-- name: ClearRecognitionSnapshotPaths :exec
UPDATE recognitions SET image_path = '', face_image_path = '' WHERE id = ?;

-- name: ClearCaptureImagePath :exec
UPDATE captures SET image_path = '' WHERE id = ?;

-- name: ClearCaptureCropPath :exec
UPDATE captures SET crop_path = '' WHERE id = ?;

-- name: ClearAlarmImagePath :exec
UPDATE alarms SET image_path = '' WHERE id = ?;

-- name: ClearAlarmCropPath :exec
UPDATE alarms SET crop_path = '' WHERE id = ?;

-- name: ClearRecognitionImagePath :exec
UPDATE recognitions SET image_path = '' WHERE id = ?;

-- name: ClearRecognitionFaceImagePath :exec
UPDATE recognitions SET face_image_path = '' WHERE id = ?;

-- name: AttachAlarmClip :execrows
UPDATE alarms SET clip_id = ?, clip_offset_ms = ? WHERE id = ?;

-- name: AttachRecognitionClip :execrows
UPDATE recognitions SET clip_id = ?, clip_offset_ms = ? WHERE id = ?;

-- name: ListRemoteRecognitions :many
SELECT id, image_path, face_image_path, captured_at
FROM recognitions
WHERE storage_backend = ?
ORDER BY captured_at ASC, id ASC
LIMIT ?;

-- name: ListRemoteRecognitionsBefore :many
SELECT id, image_path, face_image_path, captured_at
FROM recognitions
WHERE storage_backend = ? AND captured_at < ?
ORDER BY captured_at ASC, id ASC
LIMIT ?;

-- name: ListRemoteCaptures :many
SELECT id, image_path, crop_path, captured_at
FROM captures
WHERE storage_backend = ?
ORDER BY captured_at ASC, id ASC
LIMIT ?;

-- name: ListRemoteCapturesBefore :many
SELECT id, image_path, crop_path, captured_at
FROM captures
WHERE storage_backend = ? AND captured_at < ?
ORDER BY captured_at ASC, id ASC
LIMIT ?;

-- name: CountLocalRecognitions :one
SELECT COUNT(*) FROM recognitions WHERE storage_backend = 'local';

-- name: CountLocalCaptures :one
SELECT COUNT(*) FROM captures WHERE storage_backend = 'local';

-- name: CountLocalAlarms :one
SELECT COUNT(*) FROM alarms WHERE storage_backend = 'local';

-- name: ListLocalRecognitions :many
SELECT id, image_path, face_image_path, captured_at
FROM recognitions
WHERE storage_backend = 'local'
ORDER BY captured_at ASC, id ASC
LIMIT ?;

-- name: ListLocalRecognitionsAfter :many
SELECT id, image_path, face_image_path, captured_at
FROM recognitions
WHERE storage_backend = 'local'
  AND (captured_at > ? OR (captured_at = ? AND id > ?))
ORDER BY captured_at ASC, id ASC
LIMIT ?;

-- name: ListLocalCaptures :many
SELECT id, image_path, crop_path, captured_at
FROM captures
WHERE storage_backend = 'local'
ORDER BY captured_at ASC, id ASC
LIMIT ?;

-- name: ListLocalCapturesAfter :many
SELECT id, image_path, crop_path, captured_at
FROM captures
WHERE storage_backend = 'local'
  AND (captured_at > ? OR (captured_at = ? AND id > ?))
ORDER BY captured_at ASC, id ASC
LIMIT ?;

-- name: ListLocalAlarms :many
SELECT id, image_path, crop_path, captured_at
FROM alarms
WHERE storage_backend = 'local'
ORDER BY captured_at ASC, id ASC
LIMIT ?;

-- name: ListLocalAlarmsAfter :many
SELECT id, image_path, crop_path, captured_at
FROM alarms
WHERE storage_backend = 'local'
  AND (captured_at > ? OR (captured_at = ? AND id > ?))
ORDER BY captured_at ASC, id ASC
LIMIT ?;

-- name: MarkRecognitionSnapshotMigrated :exec
UPDATE recognitions SET storage_backend = ? WHERE id = ? AND storage_backend = 'local';

-- name: MarkCaptureSnapshotMigrated :exec
UPDATE captures SET storage_backend = ? WHERE id = ? AND storage_backend = 'local';

-- name: MarkAlarmSnapshotMigrated :exec
UPDATE alarms SET storage_backend = ? WHERE id = ? AND storage_backend = 'local';

-- name: QueryPersonTrajectoryPoints :many
SELECT camera_id,
       similarity AS score,
       face_image_path AS crop_path,
       image_path,
       person_name AS details,
       captured_at
FROM recognitions
WHERE camera_id IN (sqlc.slice('camera_ids'))
  AND captured_at >= ?
  AND captured_at <= ?
  AND (person_id = ? OR person_external_id = ?)
  AND matched = 1
ORDER BY captured_at ASC;

-- name: EnqueuePendingMediaDelete :execrows
INSERT OR IGNORE INTO pending_media_deletes (kind, id, queued_at)
VALUES (?, ?, ?);

-- name: ListPendingMediaDeleteIDs :many
SELECT id
FROM pending_media_deletes
WHERE kind = ?
ORDER BY queued_at ASC, id ASC;

-- name: ListPendingMediaDeleteIDsLimit :many
SELECT id
FROM pending_media_deletes
WHERE kind = ?
ORDER BY queued_at ASC, id ASC
LIMIT ?;

-- name: ClearPendingMediaDeletes :execrows
DELETE FROM pending_media_deletes
WHERE kind = ? AND id IN (sqlc.slice('ids'));

-- name: DeleteCapturesByIDs :execrows
DELETE FROM captures WHERE id IN (sqlc.slice('ids'));

-- name: DeleteRecognitionsByIDs :execrows
DELETE FROM recognitions WHERE id IN (sqlc.slice('ids'));

-- name: DeleteAlarmsByIDs :execrows
DELETE FROM alarms WHERE id IN (sqlc.slice('ids'));

-- name: DeleteExpiredCapturesByIDs :execrows
DELETE FROM captures WHERE captured_at < ? AND id IN (sqlc.slice('ids'));

-- name: DeleteExpiredRecognitionsByIDs :execrows
DELETE FROM recognitions WHERE captured_at < ? AND id IN (sqlc.slice('ids'));

-- name: ExistingAlarmIDs :many
SELECT id FROM alarms WHERE id IN (sqlc.slice('ids'));

-- name: ListAlarmClipIDs :many
SELECT id, clip_id
FROM alarms
WHERE id IN (sqlc.slice('ids')) AND clip_id IS NOT NULL AND clip_id <> '';

-- name: ListAlarmsByClipIDs :many
SELECT id, clip_id
FROM alarms
WHERE clip_id IN (sqlc.slice('clip_ids'));

-- name: ListRecognitionClipIDsByClipIDs :many
SELECT clip_id
FROM recognitions
WHERE clip_id IN (sqlc.slice('clip_ids'));

-- name: ListAlarmEvidencePathsFirst :many
SELECT id, image_path, crop_path
FROM alarms
ORDER BY id ASC
LIMIT ?;

-- name: ListAlarmEvidencePathsAfter :many
SELECT id, image_path, crop_path
FROM alarms
WHERE id > ?
ORDER BY id ASC
LIMIT ?;
