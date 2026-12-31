-- name: CreateAuditLog :one
INSERT INTO audit_logs (created_at, ip, username, action, target, detail, status, error_msg)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: CountPrunableAuditLogs :one
SELECT COUNT(*) FROM audit_logs
WHERE action != ?;

-- name: PruneOldestAuditLogs :execrows
DELETE FROM audit_logs
WHERE id IN (
    SELECT a.id FROM audit_logs AS a
    WHERE a.action != ?
    ORDER BY a.created_at ASC, a.id ASC
    LIMIT ?
);

-- name: ClearAllPrunableAuditLogs :execrows
DELETE FROM audit_logs
WHERE action != ?;

-- name: ClearPrunableAuditLogsBefore :execrows
DELETE FROM audit_logs
WHERE action != ? AND created_at < ?;
