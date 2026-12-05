-- The SQLite version of ../postgres/00013_activity_log.sql.

-- +goose Up
CREATE TABLE activity (
    id         INTEGER PRIMARY KEY,
    tenant_id  TEXT    NOT NULL REFERENCES tenants (id),
    at         TEXT    NOT NULL,
    request_id TEXT    NOT NULL,
    actor      TEXT    NOT NULL,
    user_id    TEXT    REFERENCES users (id),
    credential TEXT    NOT NULL,
    action     TEXT    NOT NULL,
    target     TEXT    NOT NULL,
    detail     TEXT    NOT NULL,
    status     INTEGER NOT NULL,
    error_code TEXT    NOT NULL
) STRICT;
CREATE INDEX activity_tenant_idx ON activity (tenant_id, at, id);

-- +goose StatementBegin
CREATE TRIGGER activity_no_update BEFORE UPDATE ON activity
BEGIN
    SELECT RAISE(ABORT, 'activity is append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER activity_no_delete BEFORE DELETE ON activity
BEGIN
    SELECT RAISE(ABORT, 'activity is append-only');
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER activity_no_delete;
DROP TRIGGER activity_no_update;
DROP TABLE activity;
