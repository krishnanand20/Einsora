-- The SQLite version of ../postgres/00014_endpoint_keys.sql.

-- +goose Up
CREATE TABLE endpoint_keys (
    id           TEXT PRIMARY KEY,
    tenant_id    TEXT NOT NULL REFERENCES tenants (id),
    workload_id  TEXT NOT NULL REFERENCES workloads (id),
    created_by   TEXT NOT NULL REFERENCES users (id),
    name         TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 64),
    prefix       TEXT NOT NULL,
    token_hash   TEXT NOT NULL UNIQUE,
    created_at   TEXT NOT NULL,
    expires_at   TEXT,
    last_used_at TEXT,
    revoked_at   TEXT
) STRICT;
CREATE INDEX endpoint_keys_workload_idx ON endpoint_keys (tenant_id, workload_id);

-- +goose Down
DROP TABLE endpoint_keys;
