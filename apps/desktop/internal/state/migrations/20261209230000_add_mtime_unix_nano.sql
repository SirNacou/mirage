-- +goose Up
ALTER TABLE local_files ADD COLUMN mtime_unix_nano INTEGER NOT NULL DEFAULT 0;
UPDATE local_files SET mtime_unix_nano = mtime_unix * 1000000000;

-- +goose Down
ALTER TABLE local_files DROP COLUMN mtime_unix_nano;
