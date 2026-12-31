-- +goose Up
CREATE TABLE IF NOT EXISTS pending_snapshot_deletes (
    id TEXT PRIMARY KEY NOT NULL,
    queued_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- +goose Down
DROP TABLE IF EXISTS pending_snapshot_deletes;
