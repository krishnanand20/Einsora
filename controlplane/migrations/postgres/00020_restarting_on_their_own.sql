-- Replicas that restart on their own (ADR-0040). restarts counts an endpoint replica's automatic
-- restarts in a row, the one scheduled included; it's 0 again once the replica has run 10 minutes
-- before failing, or its user starts it. restart_at is when the controller starts a failed replica
-- again: NULL for never, and set only while it's failed.

-- +goose Up
ALTER TABLE workloads ADD COLUMN restarts integer NOT NULL DEFAULT 0 CHECK (restarts >= 0);
ALTER TABLE workloads ADD COLUMN restart_at timestamptz
    CHECK (restart_at IS NULL OR (state = 'failed' AND kind = 'endpoint'));
CREATE INDEX workloads_restart_idx ON workloads (region, restart_at) WHERE restart_at IS NOT NULL;

-- +goose Down
DROP INDEX workloads_restart_idx;
ALTER TABLE workloads DROP COLUMN restart_at;
ALTER TABLE workloads DROP COLUMN restarts;
