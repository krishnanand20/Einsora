-- Rate limits per endpoint key (ADR-0034): requests a minute, 0 for none; and, per endpoint,
-- credential, and hour, the requests the gateway refused for being over the key's limit (they never
-- reached the model server, so they aren't in requests).

-- +goose Up
ALTER TABLE endpoint_keys ADD COLUMN requests_per_minute integer NOT NULL DEFAULT 0 CHECK (requests_per_minute >= 0);
ALTER TABLE inference_usage ADD COLUMN limited bigint NOT NULL DEFAULT 0 CHECK (limited >= 0);

-- +goose Down
ALTER TABLE inference_usage DROP COLUMN limited;
ALTER TABLE endpoint_keys DROP COLUMN requests_per_minute;
