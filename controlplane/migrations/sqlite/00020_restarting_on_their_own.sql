-- The SQLite version of ../postgres/00020_restarting_on_their_own.sql.

-- +goose Up
ALTER TABLE workloads ADD COLUMN restarts INTEGER NOT NULL DEFAULT 0 CHECK (restarts >= 0);
ALTER TABLE workloads ADD COLUMN restart_at TEXT
    CHECK (restart_at IS NULL OR (state = 'failed' AND kind = 'endpoint'));
CREATE INDEX workloads_restart_idx ON workloads (region, restart_at) WHERE restart_at IS NOT NULL;

-- +goose Down
DROP INDEX workloads_restart_idx;
ALTER TABLE workloads DROP COLUMN restart_at;
ALTER TABLE workloads DROP COLUMN restarts;
