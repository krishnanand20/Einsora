-- A restore (einsora restore, ADR-0041) loads a backup in one transaction. A replica refers to its
-- endpoint, and one taking another's place to that one, in the same table, so the order rows come
-- in can't satisfy every reference as it's inserted. Deferrable, these two are checked at commit
-- when a restore asks (SET CONSTRAINTS ALL DEFERRED); every other write checks them at once, as before.

-- +goose Up
ALTER TABLE workloads ALTER CONSTRAINT workloads_replica_of_fkey DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE workloads ALTER CONSTRAINT workloads_replaces_fkey DEFERRABLE INITIALLY IMMEDIATE;

-- +goose Down
ALTER TABLE workloads ALTER CONSTRAINT workloads_replaces_fkey NOT DEFERRABLE;
ALTER TABLE workloads ALTER CONSTRAINT workloads_replica_of_fkey NOT DEFERRABLE;
