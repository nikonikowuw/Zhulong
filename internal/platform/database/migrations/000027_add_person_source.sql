-- +goose Up
ALTER TABLE persons ADD COLUMN source TEXT NOT NULL DEFAULT 'LOCAL';
ALTER TABLE persons ADD COLUMN source_name TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE persons DROP COLUMN source_name;
ALTER TABLE persons DROP COLUMN source;
