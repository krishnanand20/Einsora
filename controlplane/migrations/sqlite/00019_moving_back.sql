-- The SQLite version of ../postgres/00019_moving_back.sql.

-- +goose Up
ALTER TABLE workloads ADD COLUMN replaces TEXT REFERENCES workloads (id)
    CHECK (replaces IS NULL OR replica_of IS NOT NULL);
ALTER TABLE workloads ADD COLUMN restarting INTEGER NOT NULL DEFAULT 0 CHECK (restarting IN (0, 1));

-- +goose Down
ALTER TABLE workloads DROP COLUMN restarting;
ALTER TABLE workloads DROP COLUMN replaces;
