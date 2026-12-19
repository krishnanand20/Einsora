-- Endpoint replicas (ADR-0038): a replica is a workload of its own. replica_of names its endpoint,
-- and replica is its number: 1 for the endpoint itself, and for every other workload.

-- +goose Up
ALTER TABLE workloads ADD COLUMN replica_of uuid REFERENCES workloads (id);
ALTER TABLE workloads ADD COLUMN replica integer NOT NULL DEFAULT 1
    CHECK (replica BETWEEN 1 AND 8 AND (replica_of IS NULL) = (replica = 1));
-- One replica per number, so two scale-ups at once can't take the same one.
CREATE UNIQUE INDEX workloads_replica_idx ON workloads (replica_of, replica)
    WHERE replica_of IS NOT NULL AND state <> 'deleted';

-- +goose Down
DROP INDEX workloads_replica_idx;
ALTER TABLE workloads DROP COLUMN replica;
ALTER TABLE workloads DROP COLUMN replica_of;
