-- The SQLite version of ../postgres/00015_inference_usage.sql.

-- +goose Up
CREATE TABLE inference_usage (
    tenant_id         TEXT    NOT NULL REFERENCES tenants (id),
    workload_id       TEXT    NOT NULL REFERENCES workloads (id),
    period_start      TEXT    NOT NULL,
    via               TEXT    NOT NULL CHECK (via IN ('endpoint_key', 'token')),
    credential_id     TEXT    NOT NULL,
    user_id           TEXT    NOT NULL REFERENCES users (id),
    requests          INTEGER NOT NULL CHECK (requests >= 0),
    errors            INTEGER NOT NULL CHECK (errors >= 0),
    prompt_tokens     INTEGER NOT NULL CHECK (prompt_tokens >= 0),
    completion_tokens INTEGER NOT NULL CHECK (completion_tokens >= 0),
    unreported        INTEGER NOT NULL CHECK (unreported >= 0),
    PRIMARY KEY (workload_id, period_start, via, credential_id)
) STRICT;
CREATE INDEX inference_usage_tenant_idx ON inference_usage (tenant_id, period_start);

-- +goose Down
DROP TABLE inference_usage;
