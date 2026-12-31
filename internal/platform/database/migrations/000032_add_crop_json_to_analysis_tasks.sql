-- +goose Up
ALTER TABLE analysis_tasks ADD COLUMN crop_json TEXT NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE analysis_tasks DROP COLUMN crop_json;
