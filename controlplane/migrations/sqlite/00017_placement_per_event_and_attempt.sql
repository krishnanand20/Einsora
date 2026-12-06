-- The SQLite version of ../postgres/00017_placement_per_event_and_attempt.sql. SQLite can't change a
-- primary key in place, so usage_records is copied into a new table with the new key.

-- +goose Up
ALTER TABLE workload_events ADD COLUMN attempt INTEGER CHECK (attempt >= 0);
ALTER TABLE workload_events ADD COLUMN placed_class TEXT;
ALTER TABLE workload_events ADD COLUMN machine_id TEXT;

CREATE TABLE usage_records_new (
    workload_id  TEXT    NOT NULL REFERENCES workloads (id),
    period_start TEXT    NOT NULL,
    attempt      INTEGER NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    tenant_id    TEXT    NOT NULL REFERENCES tenants (id),
    gpu_class    TEXT    NOT NULL,
    gpu_count    INTEGER NOT NULL CHECK (gpu_count > 0),
    seconds      INTEGER NOT NULL CHECK (seconds BETWEEN 0 AND 3600),
    created_at   TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f', 'now') || '000000Z'),
    region       TEXT    NOT NULL DEFAULT 'local',
    machine_id   TEXT    REFERENCES machines (id),
    PRIMARY KEY (workload_id, period_start, attempt)
) STRICT;
INSERT INTO usage_records_new (workload_id, period_start, tenant_id, gpu_class, gpu_count, seconds, created_at, region, machine_id)
    SELECT workload_id, period_start, tenant_id, gpu_class, gpu_count, seconds, created_at, region, machine_id FROM usage_records;
DROP TABLE usage_records;
ALTER TABLE usage_records_new RENAME TO usage_records;
CREATE INDEX usage_records_tenant_idx ON usage_records (tenant_id, period_start);

-- +goose Down
-- Fails if an hour was split between attempts: the old key allows one record per workload-hour.
CREATE TABLE usage_records_old (
    workload_id  TEXT    NOT NULL REFERENCES workloads (id),
    period_start TEXT    NOT NULL,
    tenant_id    TEXT    NOT NULL REFERENCES tenants (id),
    gpu_class    TEXT    NOT NULL,
    gpu_count    INTEGER NOT NULL CHECK (gpu_count > 0),
    seconds      INTEGER NOT NULL CHECK (seconds BETWEEN 0 AND 3600),
    created_at   TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f', 'now') || '000000Z'),
    region       TEXT    NOT NULL DEFAULT 'local',
    machine_id   TEXT    REFERENCES machines (id),
    PRIMARY KEY (workload_id, period_start)
) STRICT;
INSERT INTO usage_records_old (workload_id, period_start, tenant_id, gpu_class, gpu_count, seconds, created_at, region, machine_id)
    SELECT workload_id, period_start, tenant_id, gpu_class, gpu_count, seconds, created_at, region, machine_id FROM usage_records;
DROP TABLE usage_records;
ALTER TABLE usage_records_old RENAME TO usage_records;
CREATE INDEX usage_records_tenant_idx ON usage_records (tenant_id, period_start);
ALTER TABLE workload_events DROP COLUMN machine_id;
ALTER TABLE workload_events DROP COLUMN placed_class;
ALTER TABLE workload_events DROP COLUMN attempt;
