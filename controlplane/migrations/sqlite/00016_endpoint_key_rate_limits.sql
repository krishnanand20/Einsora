-- The SQLite version of ../postgres/00016_endpoint_key_rate_limits.sql.

-- +goose Up
ALTER TABLE endpoint_keys ADD COLUMN requests_per_minute INTEGER NOT NULL DEFAULT 0 CHECK (requests_per_minute >= 0);
ALTER TABLE inference_usage ADD COLUMN limited INTEGER NOT NULL DEFAULT 0 CHECK (limited >= 0);

-- +goose Down
ALTER TABLE inference_usage DROP COLUMN limited;
ALTER TABLE endpoint_keys DROP COLUMN requests_per_minute;
