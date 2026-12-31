-- +goose Up
-- 000041_analysis_tasks_camera_fk.up.sql
-- 为 analysis_tasks.camera_id 补齐 REFERENCES cameras(id) ON DELETE CASCADE 外键，
-- 并清理历史孤儿任务及其 task_algorithms 绑定。
--
-- ⚠️ 不能写 `PRAGMA foreign_keys = OFF`：golang-migrate 在外层套了事务，
-- SQLite 的 foreign_keys pragma 在事务内是 no-op。因此先备份 task_algorithms，
-- 重建 analysis_tasks 后再按存活 task_id 恢复 task_algorithms（对齐 000009/000014）。

CREATE TABLE temp_task_algorithms AS SELECT * FROM task_algorithms;

CREATE TABLE analysis_tasks_new (
    id TEXT PRIMARY KEY NOT NULL,
    camera_id TEXT NOT NULL UNIQUE REFERENCES cameras(id) ON DELETE CASCADE,
    enabled BOOLEAN NOT NULL DEFAULT 1,
    name TEXT NOT NULL DEFAULT '',
    crop_json TEXT NOT NULL DEFAULT '{}',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

INSERT INTO analysis_tasks_new (id, camera_id, enabled, name, crop_json, created_at, updated_at)
SELECT id, camera_id, enabled, name, crop_json, created_at, updated_at
FROM analysis_tasks
WHERE camera_id IN (SELECT id FROM cameras);

DROP TABLE analysis_tasks;

ALTER TABLE analysis_tasks_new RENAME TO analysis_tasks;

INSERT INTO task_algorithms (
    id, task_id, algorithm_id, enabled, sample_fps,
    config_json, region_config_json, schedule_json, clip_config_json,
    created_at, updated_at
)
SELECT
    id, task_id, algorithm_id, enabled, sample_fps,
    config_json, region_config_json, schedule_json, clip_config_json,
    created_at, updated_at
FROM temp_task_algorithms
WHERE task_id IN (SELECT id FROM analysis_tasks);

DROP TABLE temp_task_algorithms;

CREATE UNIQUE INDEX IF NOT EXISTS idx_analysis_tasks_camera_id ON analysis_tasks(camera_id);

-- +goose Down
-- 000041_analysis_tasks_camera_fk.down.sql
-- 回滚 analysis_tasks.camera_id 外键约束，同时保留全部现有 task_algorithms 行。

CREATE TABLE temp_task_algorithms AS SELECT * FROM task_algorithms;

CREATE TABLE analysis_tasks_new (
    id TEXT PRIMARY KEY NOT NULL,
    camera_id TEXT NOT NULL UNIQUE,
    enabled BOOLEAN NOT NULL DEFAULT 1,
    name TEXT NOT NULL DEFAULT '',
    crop_json TEXT NOT NULL DEFAULT '{}',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

INSERT INTO analysis_tasks_new (id, camera_id, enabled, name, crop_json, created_at, updated_at)
SELECT id, camera_id, enabled, name, crop_json, created_at, updated_at
FROM analysis_tasks;

DROP TABLE analysis_tasks;

ALTER TABLE analysis_tasks_new RENAME TO analysis_tasks;

INSERT INTO task_algorithms (
    id, task_id, algorithm_id, enabled, sample_fps,
    config_json, region_config_json, schedule_json, clip_config_json,
    created_at, updated_at
)
SELECT
    id, task_id, algorithm_id, enabled, sample_fps,
    config_json, region_config_json, schedule_json, clip_config_json,
    created_at, updated_at
FROM temp_task_algorithms
WHERE task_id IN (SELECT id FROM analysis_tasks);

DROP TABLE temp_task_algorithms;

CREATE UNIQUE INDEX IF NOT EXISTS idx_analysis_tasks_camera_id ON analysis_tasks(camera_id);
