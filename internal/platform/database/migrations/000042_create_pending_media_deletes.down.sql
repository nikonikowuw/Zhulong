-- 000042_create_pending_media_deletes.down.sql
-- 回滚至单类 pending_snapshot_deletes（仅保留 kind = 'snapshot' 记录）。

CREATE TABLE IF NOT EXISTS pending_snapshot_deletes (
    id TEXT PRIMARY KEY NOT NULL,
    queued_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

INSERT OR IGNORE INTO pending_snapshot_deletes (id, queued_at)
SELECT id, queued_at FROM pending_media_deletes
WHERE kind = 'snapshot';

DROP INDEX IF EXISTS idx_pending_media_deletes_order;
DROP TABLE IF EXISTS pending_media_deletes;
