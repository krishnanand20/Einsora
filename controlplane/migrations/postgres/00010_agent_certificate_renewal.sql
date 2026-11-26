-- Automatic machine-certificate renewal (ADR-0028). The fingerprint a machine's own renewal
-- replaced is kept (a token renewal clears it), so an agent whose renewal answer was lost can fetch
-- the certificate already issued for the key it sent, and nothing else. It is never accepted for
-- Sync, Output, or a new issue.

-- +goose Up
ALTER TABLE agent_certificates ADD COLUMN previous_fingerprint text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE agent_certificates DROP COLUMN previous_fingerprint;
