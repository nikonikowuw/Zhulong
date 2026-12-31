-- +goose Up
ALTER TABLE analysis_tasks ADD COLUMN region_config_json TEXT NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE analysis_tasks DROP COLUMN region_config_json;
