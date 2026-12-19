-- Moving back from a fallback (ADR-0039). replaces names the replica a new one was added to take the
-- place of, on the class its endpoint asked for, while that move is under way: it's cleared once the
-- move is done. restarting marks a workload that's stopping only to start again, on the class it
-- asked for when there's room.

-- +goose Up
ALTER TABLE workloads ADD COLUMN replaces uuid REFERENCES workloads (id)
    CHECK (replaces IS NULL OR replica_of IS NOT NULL);
ALTER TABLE workloads ADD COLUMN restarting boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE workloads DROP COLUMN restarting;
ALTER TABLE workloads DROP COLUMN replaces;
