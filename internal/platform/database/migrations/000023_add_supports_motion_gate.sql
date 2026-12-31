-- +goose Up
ALTER TABLE algorithms ADD COLUMN supports_motion_gate BOOLEAN NOT NULL DEFAULT 1;

-- +goose Down
ALTER TABLE algorithms DROP COLUMN supports_motion_gate;
