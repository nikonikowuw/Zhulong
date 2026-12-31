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
