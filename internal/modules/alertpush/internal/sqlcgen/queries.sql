-- name: CountAlertDestinationsWithCiphertext :one
SELECT COUNT(*) FROM alert_destinations
WHERE secret_ciphertext IS NOT NULL AND length(secret_ciphertext) > 0;

-- name: CountAlertDestinations :one
SELECT COUNT(*) FROM alert_destinations;

-- name: CreateAlertDestination :exec
INSERT INTO alert_destinations (
    id, name, channel_type, enabled, image_mode, mqtt_client_id,
    config_json, secret_ciphertext, filter_json, created_at, updated_at,
    events_enabled, heartbeat_enabled
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: UpdateAlertDestination :execrows
UPDATE alert_destinations
SET name = ?,
    enabled = ?,
    events_enabled = ?,
    heartbeat_enabled = ?,
    image_mode = ?,
    mqtt_client_id = ?,
    config_json = ?,
    secret_ciphertext = ?,
    filter_json = ?,
    updated_at = ?
WHERE id = ?;

-- name: SetAlertDestinationEnabled :execrows
UPDATE alert_destinations
SET enabled = ?, updated_at = ?
WHERE id = ?;

-- name: GetAlertDestinationByID :one
SELECT
    id, name, channel_type, enabled, image_mode, mqtt_client_id,
    config_json, secret_ciphertext, filter_json, created_at, updated_at,
    events_enabled, heartbeat_enabled
FROM alert_destinations
WHERE id = ?
LIMIT 1;

-- name: GetAlertDestinationByName :one
SELECT
    id, name, channel_type, enabled, image_mode, mqtt_client_id,
    config_json, secret_ciphertext, filter_json, created_at, updated_at,
    events_enabled, heartbeat_enabled
FROM alert_destinations
WHERE name = ?
LIMIT 1;

-- name: CountMQTTClientIDConflict :one
SELECT COUNT(*) FROM alert_destinations
WHERE channel_type = ? AND mqtt_client_id = ?;

-- name: CountMQTTClientIDConflictExcluding :one
SELECT COUNT(*) FROM alert_destinations
WHERE channel_type = ? AND mqtt_client_id = ? AND id != ?;

-- name: ListAlertDestinations :many
SELECT
    id, name, channel_type, enabled, image_mode, mqtt_client_id,
    config_json, secret_ciphertext, filter_json, created_at, updated_at,
    events_enabled, heartbeat_enabled
FROM alert_destinations
ORDER BY created_at ASC;

-- name: ListEnabledAlertDestinations :many
SELECT
    id, name, channel_type, enabled, image_mode, mqtt_client_id,
    config_json, secret_ciphertext, filter_json, created_at, updated_at,
    events_enabled, heartbeat_enabled
FROM alert_destinations
WHERE enabled = 1
ORDER BY created_at ASC;

-- name: DeleteAlertDestination :execrows
DELETE FROM alert_destinations
WHERE id = ?;
