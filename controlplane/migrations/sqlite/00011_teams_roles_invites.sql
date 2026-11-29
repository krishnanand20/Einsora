-- The SQLite version of ../postgres/00011_teams_roles_invites.sql.

-- +goose Up
ALTER TABLE users ADD COLUMN role TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('owner', 'admin', 'member'));
-- Every account so far was made by einsora setup: the instance's owner.
UPDATE users SET role = 'owner';
ALTER TABLE workloads ADD COLUMN user_id TEXT REFERENCES users (id);
CREATE INDEX workloads_user_idx ON workloads (tenant_id, user_id);

CREATE TABLE invites (
    id          TEXT PRIMARY KEY,
    tenant_id   TEXT NOT NULL REFERENCES tenants (id),
    email       TEXT NOT NULL CHECK (email = lower(email) AND length(CAST(email AS BLOB)) BETWEEN 3 AND 254),
    role        TEXT NOT NULL CHECK (role IN ('admin', 'member')),
    token_hash  TEXT NOT NULL UNIQUE,
    created_by  TEXT NOT NULL REFERENCES users (id),
    created_at  TEXT NOT NULL,
    expires_at  TEXT NOT NULL,
    accepted_at TEXT,
    revoked_at  TEXT
) STRICT;
CREATE INDEX invites_tenant_idx ON invites (tenant_id, created_at);

-- +goose Down
DROP TABLE invites;
DROP INDEX workloads_user_idx;
ALTER TABLE workloads DROP COLUMN user_id;
ALTER TABLE users DROP COLUMN role;
