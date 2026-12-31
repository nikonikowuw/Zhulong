-- name: GetGB28181Config :one
SELECT
    id, enabled, sip_id, sip_realm, sip_listen, sip_transport, security_profile,
    media_bind_address, media_advertised_ip, rtp_port_min, rtp_port_max,
    require_registered_device, updated_at
FROM gb28181_configs
WHERE id = 1
LIMIT 1;

-- name: UpsertGB28181Config :exec
INSERT INTO gb28181_configs (
    id, enabled, sip_id, sip_realm, sip_listen, sip_transport, security_profile,
    media_bind_address, media_advertised_ip, rtp_port_min, rtp_port_max,
    require_registered_device, updated_at
)
VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
    enabled = excluded.enabled,
    sip_id = excluded.sip_id,
    sip_realm = excluded.sip_realm,
    sip_listen = excluded.sip_listen,
    sip_transport = excluded.sip_transport,
    security_profile = excluded.security_profile,
    media_bind_address = excluded.media_bind_address,
    media_advertised_ip = excluded.media_advertised_ip,
    rtp_port_min = excluded.rtp_port_min,
    rtp_port_max = excluded.rtp_port_max,
    require_registered_device = excluded.require_registered_device,
    updated_at = excluded.updated_at;

-- name: GetGBDeviceByID :one
SELECT
    device_id, name, manufacturer, model, firmware, transport, remote_addr,
    expires_seconds, state, last_keepalive_at, registered_at, encrypted_password,
    created_at, updated_at
FROM gb_devices
WHERE device_id = ?
LIMIT 1;

-- name: GetGBDeviceAuthByID :one
SELECT device_id, expires_seconds, encrypted_password
FROM gb_devices
WHERE device_id = ?
LIMIT 1;

-- name: UpsertGBDevice :exec
INSERT INTO gb_devices (
    device_id, name, manufacturer, model, firmware, transport, remote_addr,
    expires_seconds, state, last_keepalive_at, registered_at, encrypted_password,
    created_at, updated_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(device_id) DO UPDATE SET
    name = excluded.name,
    manufacturer = excluded.manufacturer,
    model = excluded.model,
    firmware = excluded.firmware,
    transport = excluded.transport,
    remote_addr = excluded.remote_addr,
    expires_seconds = excluded.expires_seconds,
    state = excluded.state,
    last_keepalive_at = excluded.last_keepalive_at,
    registered_at = excluded.registered_at,
    encrypted_password = excluded.encrypted_password,
    updated_at = excluded.updated_at;

-- name: ListGBDevices :many
SELECT
    device_id, name, manufacturer, model, firmware, transport, remote_addr,
    expires_seconds, state, last_keepalive_at, registered_at, encrypted_password,
    created_at, updated_at
FROM gb_devices
ORDER BY device_id ASC;

-- name: CountGBChannelsByDevice :many
SELECT device_id, CAST(COUNT(*) AS INTEGER) AS count
FROM gb_channels
GROUP BY device_id;

-- name: CountGBDevicesWithPassword :one
SELECT COUNT(*) FROM gb_devices
WHERE encrypted_password IS NOT NULL AND length(encrypted_password) > 0;

-- name: CountGBDevices :one
SELECT COUNT(*) FROM gb_devices;

-- name: CountOnlineGBDevices :one
SELECT COUNT(*) FROM gb_devices
WHERE state = 'online';

-- name: CountGBDevicesByID :one
SELECT COUNT(*) FROM gb_devices
WHERE device_id = ?;

-- name: MarkGBDeviceRegistered :execrows
UPDATE gb_devices
SET state = 'online',
    remote_addr = ?,
    transport = ?,
    expires_seconds = ?,
    registered_at = ?,
    updated_at = ?
WHERE device_id = ?;

-- name: MarkGBDeviceUnregistered :exec
UPDATE gb_devices
SET state = 'offline',
    remote_addr = NULL,
    updated_at = ?
WHERE device_id = ?;

-- name: TouchGBDeviceKeepalive :execrows
UPDATE gb_devices
SET last_keepalive_at = ?,
    updated_at = ?
WHERE device_id = ? AND state = 'online';

-- name: ResetOnlineGBDevices :execrows
UPDATE gb_devices
SET state = 'offline',
    remote_addr = NULL,
    updated_at = ?
WHERE state = 'online';

-- name: ListOnlineGBDevicesForSweep :many
SELECT device_id, registered_at, expires_seconds, last_keepalive_at
FROM gb_devices
WHERE state = 'online';

-- name: MarkGBDevicesOfflineByIDs :execrows
UPDATE gb_devices
SET state = 'offline',
    remote_addr = NULL,
    updated_at = ?
WHERE device_id IN (sqlc.slice('device_ids')) AND state = 'online';

-- name: DeleteGBDeviceByID :execrows
DELETE FROM gb_devices
WHERE device_id = ?;

-- name: UpsertGBChannel :exec
INSERT INTO gb_channels (
    device_id, channel_id, name, manufacturer, model, owner, civil_code, address,
    parental, parent_id, safety_way, register_way, ptz_type,
    resolution_width, resolution_height, camera_id, created_at, updated_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(device_id, channel_id) DO UPDATE SET
    name = excluded.name,
    manufacturer = excluded.manufacturer,
    model = excluded.model,
    owner = excluded.owner,
    civil_code = excluded.civil_code,
    address = excluded.address,
    parental = excluded.parental,
    parent_id = excluded.parent_id,
    safety_way = excluded.safety_way,
    register_way = excluded.register_way,
    ptz_type = excluded.ptz_type,
    resolution_width = excluded.resolution_width,
    resolution_height = excluded.resolution_height,
    updated_at = excluded.updated_at;

-- name: ListUnboundGBChannelIDs :many
SELECT channel_id FROM gb_channels
WHERE device_id = ? AND camera_id IS NULL;

-- name: DeleteUnboundGBChannelsByIDs :exec
DELETE FROM gb_channels
WHERE device_id = ? AND camera_id IS NULL AND channel_id IN (sqlc.slice('channel_ids'));

-- name: ListGBChannelsByDevice :many
SELECT
    device_id, channel_id, name, manufacturer, model, owner, civil_code, address,
    parental, parent_id, safety_way, register_way, ptz_type,
    resolution_width, resolution_height, camera_id, created_at, updated_at
FROM gb_channels
WHERE device_id = ?
ORDER BY channel_id ASC;

-- name: GetGBChannel :one
SELECT
    device_id, channel_id, name, manufacturer, model, owner, civil_code, address,
    parental, parent_id, safety_way, register_way, ptz_type,
    resolution_width, resolution_height, camera_id, created_at, updated_at
FROM gb_channels
WHERE device_id = ? AND channel_id = ?
LIMIT 1;

-- name: CountGBChannel :one
SELECT COUNT(*) FROM gb_channels
WHERE device_id = ? AND channel_id = ?;

-- name: CountBoundGBChannelsByDevice :one
SELECT COUNT(*) FROM gb_channels
WHERE device_id = ? AND camera_id IS NOT NULL;

-- name: BindGBChannelCamera :execrows
UPDATE gb_channels
SET camera_id = ?, updated_at = ?
WHERE device_id = ? AND channel_id = ? AND camera_id IS NULL;
