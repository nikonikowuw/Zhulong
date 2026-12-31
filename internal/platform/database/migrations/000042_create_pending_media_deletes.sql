-- +goose Up
-- 000042_create_pending_media_deletes.up.sql
-- 将 pending_snapshot_deletes 泛化为 pending_media_deletes，统一承载
-- snapshot / alarm / clip 三类异步对账删除的持久化 outbox。

CREATE TABLE IF NOT EXISTS pending_media_deletes (
    kind TEXT NOT NULL CHECK (kind IN ('snapshot', 'alarm', 'clip')),
    id TEXT NOT NULL,
    queued_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (kind, id)
);

CREATE INDEX IF NOT EXISTS idx_pending_media_deletes_order
    ON pending_media_deletes(kind, queued_at, id);

INSERT OR IGNORE INTO pending_media_deletes (kind, id, queued_at)
SELECT 'snapshot', id, queued_at FROM pending_snapshot_deletes;

DROP TABLE IF EXISTS pending_snapshot_deletes;

-- +goose Down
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
