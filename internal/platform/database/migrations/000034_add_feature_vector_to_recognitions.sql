-- +goose Up
ALTER TABLE recognitions ADD COLUMN feature_vector BLOB;

-- +goose Down
ALTER TABLE recognitions DROP COLUMN feature_vector;
