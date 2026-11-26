-- Agent enrollment and public machine certificates (ADR-0027).
-- Raw tokens and private keys are never stored in the database.
-- +goose Up
CREATE TABLE agent_enrollments (
    id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL REFERENCES tenants (id),
    machine_id uuid NOT NULL,
    name TEXT NOT NULL,
    region TEXT NOT NULL CHECK (length(region) > 0),
    token_hash TEXT NOT NULL UNIQUE,
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    used_at timestamptz,
    revoked_at timestamptz,
    public_key_hash TEXT NOT NULL DEFAULT '',
    expected_fingerprint TEXT NOT NULL DEFAULT ''
);
CREATE INDEX agent_enrollments_tenant_idx ON agent_enrollments (tenant_id, created_at);
CREATE TABLE agent_certificates (
    machine_id uuid PRIMARY KEY REFERENCES machines (id),
    tenant_id uuid NOT NULL REFERENCES tenants (id),
    fingerprint TEXT NOT NULL UNIQUE,
    certificate bytea NOT NULL,
    not_before timestamptz NOT NULL,
    not_after timestamptz NOT NULL,
    revoked_at timestamptz
);
CREATE INDEX agent_certificates_tenant_idx ON agent_certificates (tenant_id, machine_id);
-- +goose Down
DROP TABLE agent_certificates;
DROP TABLE agent_enrollments;
