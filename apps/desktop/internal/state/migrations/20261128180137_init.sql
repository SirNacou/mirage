-- +goose Up
CREATE TABLE sync_cursor (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    last_sync_seq INTEGER NOT NULL DEFAULT 0
);

INSERT INTO sync_cursor (id, last_sync_seq) VALUES (1, 0);

CREATE TABLE local_files (
    relative_path TEXT PRIMARY KEY,
    size INTEGER NOT NULL,
    mtime_unix INTEGER NOT NULL,
    last_synced_seq INTEGER NOT NULL,
    chunks_json TEXT NOT NULL
);

-- +goose Down
DROP TABLE local_files;
DROP TABLE sync_cursor;