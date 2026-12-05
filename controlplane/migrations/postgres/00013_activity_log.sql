-- The activity log (ADR-0031): every action someone takes in a team through the API, whether it
-- succeeded or was refused, with its request ID. Never a request body, a password, or a token. A
-- team's admins read it; a member reads their own. Append-only, like workload_events.

-- +goose Up
CREATE TABLE activity (
    id         bigserial   PRIMARY KEY,
    tenant_id  uuid        NOT NULL REFERENCES tenants (id),
    at         timestamptz NOT NULL,
    request_id text        NOT NULL,
    actor      text        NOT NULL,
    user_id    uuid        REFERENCES users (id),
    credential text        NOT NULL,
    action     text        NOT NULL,
    target     text        NOT NULL,
    detail     text        NOT NULL,
    status     integer     NOT NULL,
    error_code text        NOT NULL
);
CREATE INDEX activity_tenant_idx ON activity (tenant_id, at, id);

CREATE TRIGGER activity_append_only
    BEFORE UPDATE OR DELETE ON activity
    FOR EACH ROW EXECUTE FUNCTION tensora_forbid_mutation();

-- +goose Down
DROP TRIGGER activity_append_only ON activity;
DROP TABLE activity;
