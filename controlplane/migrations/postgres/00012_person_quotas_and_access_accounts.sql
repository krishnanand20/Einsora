-- Per-person GPU limits, and the account behind each access ticket (ADR-0030). A team's quota may
-- cap what one person holds of a class at once; an account may have its own cap instead, set by the
-- team's admins. An access ticket records the account that opened it, so the access proxy can end
-- the session when that account is disabled or can no longer see the workload.

-- +goose Up
ALTER TABLE quotas ADD COLUMN max_gpus_per_person integer CHECK (max_gpus_per_person IS NULL OR max_gpus_per_person >= 0);

CREATE TABLE account_quotas (
    tenant_id uuid    NOT NULL REFERENCES tenants (id),
    user_id   uuid    NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    gpu_class text    NOT NULL,
    max_gpus  integer NOT NULL CHECK (max_gpus >= 0),
    PRIMARY KEY (user_id, gpu_class)
);
CREATE INDEX account_quotas_tenant_idx ON account_quotas (tenant_id);

ALTER TABLE access_tickets ADD COLUMN user_id uuid REFERENCES users (id);

-- +goose Down
ALTER TABLE access_tickets DROP COLUMN user_id;
DROP TABLE account_quotas;
ALTER TABLE quotas DROP COLUMN max_gpus_per_person;
