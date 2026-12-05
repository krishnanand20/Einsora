-- Endpoint keys (ADR-0032): a key calls one model endpoint's API and nothing else. Only its SHA-256 is
-- stored; it acts for the account that made it, while that account is active and may see the endpoint.

-- +goose Up
CREATE TABLE endpoint_keys (
    id           uuid        PRIMARY KEY,
    tenant_id    uuid        NOT NULL REFERENCES tenants (id),
    workload_id  uuid        NOT NULL REFERENCES workloads (id),
    created_by   uuid        NOT NULL REFERENCES users (id),
    name         text        NOT NULL CHECK (length(name) BETWEEN 1 AND 64),
    prefix       text        NOT NULL,
    token_hash   text        NOT NULL UNIQUE,
    created_at   timestamptz NOT NULL,
    expires_at   timestamptz,
    last_used_at timestamptz,
    revoked_at   timestamptz
);
CREATE INDEX endpoint_keys_workload_idx ON endpoint_keys (tenant_id, workload_id);

-- +goose Down
DROP TABLE endpoint_keys;
