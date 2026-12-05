-- Model requests through the inference gateway (ADR-0033), summed per endpoint, credential, and UTC
-- hour: requests, errors, and the tokens the model server reported. credential_id is the endpoint
-- key's ID (via endpoint_key) or the API token's account (via token).

-- +goose Up
CREATE TABLE inference_usage (
    tenant_id         uuid        NOT NULL REFERENCES tenants (id),
    workload_id       uuid        NOT NULL REFERENCES workloads (id),
    period_start      timestamptz NOT NULL,
    via               text        NOT NULL CHECK (via IN ('endpoint_key', 'token')),
    credential_id     uuid        NOT NULL,
    user_id           uuid        NOT NULL REFERENCES users (id),
    requests          bigint      NOT NULL CHECK (requests >= 0),
    errors            bigint      NOT NULL CHECK (errors >= 0),
    prompt_tokens     bigint      NOT NULL CHECK (prompt_tokens >= 0),
    completion_tokens bigint      NOT NULL CHECK (completion_tokens >= 0),
    unreported        bigint      NOT NULL CHECK (unreported >= 0),
    PRIMARY KEY (workload_id, period_start, via, credential_id)
);
CREATE INDEX inference_usage_tenant_idx ON inference_usage (tenant_id, period_start);

-- +goose Down
DROP TABLE inference_usage;
