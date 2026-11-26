-- Agent enrollment and public machine certificates (ADR-0027).
-- Raw tokens and private keys are never stored in the database.
-- +goose Up
CREATE TABLE agent_enrollments (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants (id),
    machine_id TEXT NOT NULL,
    name TEXT NOT NULL,
    region TEXT NOT NULL CHECK (length(region) > 0),
    token_hash TEXT NOT NULL UNIQUE,
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    used_at TEXT,
    revoked_at TEXT,
    public_key_hash TEXT NOT NULL DEFAULT '',
    expected_fingerprint TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX agent_enrollments_tenant_idx ON agent_enrollments (tenant_id, created_at);
CREATE TABLE agent_certificates (
    machine_id TEXT PRIMARY KEY REFERENCES machines (id),
    tenant_id TEXT NOT NULL REFERENCES tenants (id),
    fingerprint TEXT NOT NULL UNIQUE,
    certificate BLOB NOT NULL,
    not_before TEXT NOT NULL,
    not_after TEXT NOT NULL,
    revoked_at TEXT
) STRICT;
CREATE INDEX agent_certificates_tenant_idx ON agent_certificates (tenant_id, machine_id);
-- +goose Down
DROP TABLE agent_certificates;
DROP TABLE agent_enrollments;
