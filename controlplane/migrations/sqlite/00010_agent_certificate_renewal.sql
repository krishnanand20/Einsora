-- The SQLite version of ../postgres/00010_agent_certificate_renewal.sql.

-- +goose Up
ALTER TABLE agent_certificates ADD COLUMN previous_fingerprint TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE agent_certificates DROP COLUMN previous_fingerprint;
