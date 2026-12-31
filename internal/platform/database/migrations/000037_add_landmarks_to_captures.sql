-- +goose Up
ALTER TABLE captures ADD COLUMN landmarks_json TEXT NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE captures DROP COLUMN landmarks_json;
