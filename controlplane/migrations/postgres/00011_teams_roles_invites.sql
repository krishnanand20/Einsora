-- Teams, roles, and invites (ADR-0029). A team is a tenant. Every account gets a role: the owner
-- runs the instance, an admin organizes a team, a member sees their own workloads; workloads record
-- the account that made them. Invites are one-time links, stored only as their token's SHA-256.

-- +goose Up
ALTER TABLE users ADD COLUMN role text NOT NULL DEFAULT 'member' CHECK (role IN ('owner', 'admin', 'member'));
-- Every account so far was made by einsora setup: the instance's owner.
UPDATE users SET role = 'owner';
ALTER TABLE workloads ADD COLUMN user_id uuid REFERENCES users (id);
CREATE INDEX workloads_user_idx ON workloads (tenant_id, user_id);

CREATE TABLE invites (
    id          uuid        PRIMARY KEY,
    tenant_id   uuid        NOT NULL REFERENCES tenants (id),
    email       text        NOT NULL CHECK (email = lower(email) AND length(email) BETWEEN 3 AND 254),
    role        text        NOT NULL CHECK (role IN ('admin', 'member')),
    token_hash  text        NOT NULL UNIQUE,
    created_by  uuid        NOT NULL REFERENCES users (id),
    created_at  timestamptz NOT NULL,
    expires_at  timestamptz NOT NULL,
    accepted_at timestamptz,
    revoked_at  timestamptz
);
CREATE INDEX invites_tenant_idx ON invites (tenant_id, created_at);

-- +goose Down
DROP TABLE invites;
DROP INDEX workloads_user_idx;
ALTER TABLE workloads DROP COLUMN user_id;
ALTER TABLE users DROP COLUMN role;
