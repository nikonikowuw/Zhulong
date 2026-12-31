-- +goose Up
ALTER TABLE task_algorithms ADD COLUMN schedule_json TEXT NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE task_algorithms DROP COLUMN schedule_json;
