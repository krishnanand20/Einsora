-- The SQLite version of ../postgres/00012_person_quotas_and_access_accounts.sql.

-- +goose Up
ALTER TABLE quotas ADD COLUMN max_gpus_per_person INTEGER CHECK (max_gpus_per_person IS NULL OR max_gpus_per_person >= 0);

CREATE TABLE account_quotas (
    tenant_id TEXT    NOT NULL REFERENCES tenants (id),
    user_id   TEXT    NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    gpu_class TEXT    NOT NULL,
    max_gpus  INTEGER NOT NULL CHECK (max_gpus >= 0),
    PRIMARY KEY (user_id, gpu_class)
) STRICT;
CREATE INDEX account_quotas_tenant_idx ON account_quotas (tenant_id);

ALTER TABLE access_tickets ADD COLUMN user_id TEXT REFERENCES users (id);

-- +goose Down
ALTER TABLE access_tickets DROP COLUMN user_id;
DROP TABLE account_quotas;
ALTER TABLE quotas DROP COLUMN max_gpus_per_person;
