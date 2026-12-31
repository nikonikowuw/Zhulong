-- +goose Up
ALTER TABLE system_async_jobs ADD COLUMN error_code TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE system_async_jobs DROP COLUMN error_code;
