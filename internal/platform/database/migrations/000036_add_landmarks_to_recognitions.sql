-- +goose Up
ALTER TABLE recognitions ADD COLUMN landmarks_json TEXT NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE recognitions DROP COLUMN landmarks_json;
